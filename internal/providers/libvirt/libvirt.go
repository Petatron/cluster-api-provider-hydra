/*
Copyright 2026.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

// Package libvirt implements providers.MachineProvider on top of libvirt/KVM.
//
// It uses github.com/digitalocean/go-libvirt, which speaks libvirt's RPC wire
// protocol in pure Go. The alternative, libvirt.org/go/libvirt, is the official
// binding but requires cgo and libvirt headers at build time -- which would mean
// abandoning CGO_ENABLED=0 and the distroless/static runtime image this project
// already builds, and installing libvirt-dev on every CI runner. Speaking the
// protocol directly also serves architectural principle 9: the hypervisor may be
// remote, and a wire protocol reaches it where a local C library does not.
package libvirt

import (
	"bytes"
	"context"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"net"
	"path/filepath"
	"strings"
	"sync"
	"time"

	golibvirt "github.com/digitalocean/go-libvirt"

	logf "sigs.k8s.io/controller-runtime/pkg/log"

	"github.com/Petatron/cluster-api-provider-hydra/internal/cloudinit"
	"github.com/Petatron/cluster-api-provider-hydra/internal/providers"
)

// defaultRPCTimeout bounds a provider call when the caller did not set a
// deadline. DialTimeout only covers connection establishment; without this, a
// libvirt that accepts the TCP handshake and then stops answering would hold a
// reconcile worker until manager shutdown.
const defaultRPCTimeout = 30 * time.Second

// defaultConnectTimeout is DialTimeout when none was configured. It is the one
// connect default: New applies it, and tlsDialer falls back to it, so the two
// zero-value paths cannot disagree.
const defaultConnectTimeout = 10 * time.Second

// call runs a libvirt RPC under the caller's context.
//
// go-libvirt's generated API is context-free: DomainCreate and friends take no
// ctx and block until the daemon answers. That is a poor fit for a provider
// whose contract promises cancellation and whose hypervisor may be across a WAN
// hop, so every RPC goes through here.
//
// Cancelling cannot abort an in-flight RPC directly, so on timeout the
// connection is recycled. That is not tidiness: go-libvirt registers a callback
// per in-flight call and the goroutine behind it blocks until the daemon
// answers, so a daemon that accepts connections but stops replying would
// otherwise leak one goroutine and one callback per timeout, per machine,
// growing for as long as the controller runs. Dropping the connection fails
// those calls immediately and ensureConnected redials on next use.
//
// The remaining cost is a reconnect after any timeout, which is the right trade
// against unbounded growth.
//
// fn is given the client to send the RPC on. call notes that client together
// with the socket it was installed on, and on timeout drops only that socket,
// and only if a reconnect has not replaced it since (PET-68). fn must use the
// client it is given, never p.client(): a reconnect between the two would send
// the RPC on a socket the timeout does not know about.
func call[T any](ctx context.Context, p *Provider, fn func(lv client) (T, error)) (T, error) {
	type result struct {
		val T
		err error
	}
	ch := make(chan result, 1)
	lv, conn := p.connection()
	go func() {
		val, err := fn(lv)
		ch <- result{val, err}
	}()

	select {
	case <-ctx.Done():
		p.recycleConn(conn)
		var zero T
		return zero, ctx.Err()
	case r := <-ch:
		return r.val, r.err
	}
}

// callVoid is call for RPCs that return only an error.
func callVoid(ctx context.Context, p *Provider, fn func(lv client) error) error {
	_, err := call(ctx, p, func(lv client) (struct{}, error) { return struct{}{}, fn(lv) })
	return err
}

// addrSourceLease selects the DHCP lease table as the address source.
//
// The generated API takes a uint32 while the constant is typed
// DomainInterfaceAddressesSource, so the conversion is required; naming it here
// keeps that out of the call site.
const addrSourceLease = uint32(golibvirt.DomainInterfaceAddressesSrcLease)

// addrSourceAgent asks the QEMU guest agent, which reports addresses the host's
// DHCP lease table never sees -- statically configured guests, or any guest on a
// network libvirt does not serve DHCP for.
const addrSourceAgent = uint32(golibvirt.DomainInterfaceAddressesSrcAgent)

// Config describes how to reach libvirt and where to put what it creates.
type Config struct {
	// URI is a libvirt connection URI, e.g. "qemu:///system". Empty means
	// qemu:///system over the local socket.
	URI string

	// RemoteAddr, when set, is host or host:port of a remote libvirt daemon.
	// Remote connections use TLS (libvirt's default listen, port 16514). Set
	// Insecure to use plaintext TCP instead, and only then across a trusted
	// tunnel.
	RemoteAddr string

	// Insecure dials RemoteAddr over raw TCP rather than TLS. Privileged
	// domain RPCs travel in the clear, so this is for a trusted tunnel only.
	Insecure bool

	// PKIPath is a directory containing clientcert.pem, clientkey.pem and
	// cacert.pem. Empty uses go-libvirt's default search paths.
	PKIPath string

	// Credentials, when set, is the TLS client PKI itself, held in memory
	// rather than read from PKIPath -- how a connection named by one cluster
	// carries credentials of its own (PET-38). It needs RemoteAddr and TLS:
	// with Insecure, or with no remote address, there is no TLS to use it in,
	// and New refuses rather than ignore it.
	Credentials *TLSCredentials

	// StoragePool is the libvirt pool that machine disks are created in.
	StoragePool string

	// BaseImage is the volume name of the backing image machines are cloned from.
	BaseImage string

	// DialTimeout bounds connection establishment on every transport. Defaults
	// to 10s. For TLS it covers the connect, the handshake and libvirtd's
	// certificate-verification reply together.
	DialTimeout time.Duration

	// RPCTimeout bounds each exported provider call when the caller did not
	// set a deadline. Defaults to 30s.
	RPCTimeout time.Duration
}

// TLSCredentials is the TLS client identity a Config can carry in memory. It
// lives in providers so a controller can hand credentials over without
// importing this backend; see providers.TLSCredentials, which never prints its
// key.
type TLSCredentials = providers.TLSCredentials

// Hypervisor names the endpoint cfg reaches, for metrics and logs: host:port for
// a remote daemon as written, with the transport's default port filled in, or
// "local" for the local socket whatever its URI. It is a label, not an identity:
// the same daemon reached by IP and by hostname gets two names.
func (c Config) Hypervisor() string {
	if c.RemoteAddr == "" {
		return "local"
	}
	host, port, err := splitRemoteAddr(c.RemoteAddr)
	if err != nil {
		return c.RemoteAddr
	}
	if port == "" {
		port = defaultTLSPort
		if c.Insecure {
			port = defaultTCPPort
		}
	}
	return net.JoinHostPort(host, port)
}

// errProviderClosed is returned by every call on a Provider after Close.
var errProviderClosed = errors.New("libvirt: the connection was closed")

// defaultTCPPort is libvirtd's plain-TCP port, used when an insecure remote
// address names none.
const defaultTCPPort = "16509"

// client is the part of go-libvirt's API this provider calls. *golibvirt.Libvirt
// is the only production implementation; the interface exists so the failure
// paths of Create and teardown can be driven without a hypervisor, which is the
// only way to produce most of them on demand.
type client interface {
	ConnectToURI(uri golibvirt.ConnectURI) error
	ConnectGetHostname() (string, error)
	Disconnect() error
	IsConnected() bool

	DomainLookupByName(name string) (golibvirt.Domain, error)
	DomainLookupByUUID(uuid golibvirt.UUID) (golibvirt.Domain, error)
	DomainDefineXML(desc string) (golibvirt.Domain, error)
	DomainIsActive(dom golibvirt.Domain) (int32, error)
	DomainGetXMLDesc(dom golibvirt.Domain, flags golibvirt.DomainXMLFlags) (string, error)
	DomainCreate(dom golibvirt.Domain) error
	DomainSetAutostart(dom golibvirt.Domain, autostart int32) error
	DomainDestroy(dom golibvirt.Domain) error
	DomainUndefineFlags(dom golibvirt.Domain, flags golibvirt.DomainUndefineFlagsValues) error
	DomainGetState(dom golibvirt.Domain, flags uint32) (int32, int32, error)
	DomainInterfaceAddresses(dom golibvirt.Domain, source, flags uint32) ([]golibvirt.DomainInterface, error)
	QEMUDomainAgentCommand(dom golibvirt.Domain, cmd string, timeout int32, flags uint32) (golibvirt.OptString, error)
	DomainGetMetadata(dom golibvirt.Domain, typ int32, uri golibvirt.OptString, flags golibvirt.DomainModificationImpact) (string, error)
	DomainSetMetadata(dom golibvirt.Domain, typ int32, metadata, key, uri golibvirt.OptString, flags golibvirt.DomainModificationImpact) error
	ConnectListAllDomains(needResults int32, flags golibvirt.ConnectListAllDomainsFlags) ([]golibvirt.Domain, uint32, error)

	ConnectListAllStoragePools(needResults int32, flags golibvirt.ConnectListAllStoragePoolsFlags) ([]golibvirt.StoragePool, uint32, error)
	StoragePoolLookupByName(name string) (golibvirt.StoragePool, error)
	StoragePoolIsActive(pool golibvirt.StoragePool) (int32, error)
	StoragePoolGetXMLDesc(pool golibvirt.StoragePool, flags golibvirt.StorageXMLFlags) (string, error)
	StorageVolCreateXML(pool golibvirt.StoragePool, desc string, flags golibvirt.StorageVolCreateFlags) (golibvirt.StorageVol, error)
	StorageVolLookupByName(pool golibvirt.StoragePool, name string) (golibvirt.StorageVol, error)
	StorageVolGetPath(vol golibvirt.StorageVol) (string, error)
	StorageVolUpload(vol golibvirt.StorageVol, r io.Reader, offset, length uint64, flags golibvirt.StorageVolUploadFlags) error
	StorageVolDelete(vol golibvirt.StorageVol, flags golibvirt.StorageVolDeleteFlags) error

	NetworkLookupByName(name string) (golibvirt.Network, error)
	NetworkDefineXML(desc string) (golibvirt.Network, error)
	NetworkIsActive(n golibvirt.Network) (int32, error)
	NetworkCreate(n golibvirt.Network) error
	NetworkSetAutostart(n golibvirt.Network, autostart int32) error
	NetworkGetXMLDesc(n golibvirt.Network, flags uint32) (string, error)
	NetworkDestroy(n golibvirt.Network) error
	NetworkUndefine(n golibvirt.Network) error
}

var _ client = (*golibvirt.Libvirt)(nil)

// Provider implements providers.MachineProvider against libvirt.
type Provider struct {
	cfg Config
	uri golibvirt.ConnectURI

	// lv is the go-libvirt client. Read it through client(): every successful
	// reconnect replaces it (PET-67, see ensureConnected).
	lvMu sync.RWMutex
	lv   client
	// lvConn is the socket lv was connected on, recorded when lv is installed,
	// so a timed-out RPC can drop the socket its client used and no other
	// (PET-68). The dialer's current socket is not that: while a reconnect
	// runs, it is the new attempt's, and lv is still the old client. Nil when
	// the socket was detached before lv was installed. Guarded by lvMu.
	lvConn net.Conn
	// newClient builds a fresh client on the same dialer, for each reconnect.
	// Nil keeps the one client for good, which is what the fakes in tests
	// want: they have no disconnect watcher to race.
	newClient func() client

	// mu guards the connection state below.
	mu sync.Mutex
	// dial is non-nil while a reconnect is in flight. Concurrent callers wait on
	// it rather than opening a second connection, so a burst of reconciles
	// against a slow hypervisor produces one dial and not one per machine.
	dial *dialAttempt
	// closed is set by Close. A closed provider never reconnects: every call
	// fails with errProviderClosed. Otherwise a caller still holding it after
	// the pool closed it would quietly open a connection nothing tracks or
	// ever closes (PET-38).
	closed bool

	// dialer is the transport, retained so a stalled connection can be dropped
	// without waiting on the daemon to acknowledge it.
	dialer *trackingDialer

	// host is the daemon's own hostname, asked once and kept: the identity
	// managed-network locks are keyed by (see lockNetwork). Guarded by mu.
	host string
}

var _ providers.MachineProvider = (*Provider)(nil)

// client returns the current go-libvirt client.
func (p *Provider) client() client {
	p.lvMu.RLock()
	defer p.lvMu.RUnlock()
	return p.lv
}

// dialAttempt is one reconnect, shared by every caller that finds the
// connection down while it runs.
type dialAttempt struct {
	// done is closed when the attempt finishes; err is its result.
	done chan struct{}
	err  error
	// waiters counts the callers that joined the attempt and have not given up
	// on it, so it is abandoned only once none of them wants it. It only
	// matters while the attempt is in flight, so callers that see it finish
	// leave it alone. Guarded by Provider.mu.
	waiters int
}

// New connects to libvirt and returns a Provider.
//
// The caller owns the connection and must call Close.
func New(ctx context.Context, cfg Config) (*Provider, error) {
	if cfg.DialTimeout == 0 {
		cfg.DialTimeout = defaultConnectTimeout
	}
	if cfg.RPCTimeout == 0 {
		cfg.RPCTimeout = defaultRPCTimeout
	}
	// StoragePool and BaseImage are both deliberately optional here, and refusing
	// to construct without them would defeat the point of HydraCluster.
	//
	// Construction happens before any object is read, so a pool required at this
	// point is required process-wide -- which would mean a cluster naming its own
	// pool still had to invent a dummy flag value just to let the manager start.
	// An unset pool is still a configuration error, it just belongs to whichever
	// cluster failed to name one: lookupPoolNamed reports it terminally, against
	// the object that can actually be fixed.

	dialer, err := newDialer(cfg)
	if err != nil {
		return nil, err
	}
	// The dial bound must exceed the handshake budget, or a slow but healthy
	// hypervisor would be cut off before it finished.
	tracked := newTrackingDialer(dialer, cfg.DialTimeout+cfg.RPCTimeout)
	lv := golibvirt.NewWithDialer(tracked)

	uri := golibvirt.QEMUSystem
	if cfg.URI != "" {
		uri = golibvirt.ConnectURI(cfg.URI)
	}

	// The initial handshake needs the same deadline as everything else.
	// ConnectToURI does not take a context, and go-libvirt's connect and
	// authentication exchange waits indefinitely for replies -- so a daemon that
	// accepts the socket and then stops answering would hang manager startup
	// forever, with no reconcile loop yet running to time out.
	//
	// DialTimeout alone does not cover this: it bounds establishing the
	// connection, not the protocol exchange that follows.
	ctx, cancel := context.WithTimeout(ctx, cfg.DialTimeout+cfg.RPCTimeout)
	defer cancel()

	done := make(chan error, 1)
	go func() { done <- lv.ConnectToURI(uri) }()

	select {
	case <-ctx.Done():
		// Abandon the attempt rather than Disconnect. Disconnect would send a close
		// RPC and wait for a reply from the very daemon that has stopped replying,
		// so it would block here just as the handshake did. And not a plain
		// forceClose: if the dial has not produced its socket yet there is nothing
		// to close, and this dialer is discarded with the failed New, so a socket
		// arriving later would never be closed by anyone (PET-66).
		closeDetached(tracked.abandonAttempt())
		return nil, fmt.Errorf("libvirt: connecting to %q: %w", uri, ctx.Err())
	case err := <-done:
		if err != nil {
			return nil, fmt.Errorf("libvirt: connecting to %q: %w", uri, err)
		}
	}
	return &Provider{
		cfg: cfg, lv: lv, lvConn: tracked.current(), uri: uri, dialer: tracked,
		newClient: func() client { return golibvirt.NewWithDialer(tracked) },
	}, nil
}

// Close releases the libvirt connection.
//
// Tries a graceful Disconnect, but bounded. Disconnect is a request/reply
// exchange, so against a daemon that has stopped answering it blocks -- and
// during shutdown that means hanging until Kubernetes sends SIGKILL, or
// indefinitely when run locally. The socket is force-closed if the polite
// version does not return promptly.
func (p *Provider) Close() error {
	p.mu.Lock()
	p.closed = true
	p.mu.Unlock()

	done := make(chan error, 1)
	go func() { done <- p.client().Disconnect() }()

	select {
	case err := <-done:
		if err != nil {
			// go-libvirt's Disconnect returns before closing its socket when the
			// close RPC itself fails, so the socket is still open here. Close it;
			// nothing else will.
			p.recycle()
		}
		return err
	case <-time.After(closeGracePeriod):
		p.recycle()
		return nil
	}
}

// closeGracePeriod is how long a polite disconnect gets before the socket is
// dropped from under it.
const closeGracePeriod = 5 * time.Second

// begin arms a deadline and reconnects if libvirtd dropped us. Every exported
// method goes through here so a stalled RPC cannot occupy a reconcile worker
// until process exit, and so a WAN blip does not require a pod restart.
func (p *Provider) begin(ctx context.Context) (context.Context, context.CancelFunc, error) {
	ctx, cancel := p.withRPCDeadline(ctx)
	if err := p.ensureConnected(ctx); err != nil {
		cancel()
		return nil, nil, err
	}
	return ctx, cancel, nil
}

func (p *Provider) withRPCDeadline(ctx context.Context) (context.Context, context.CancelFunc) {
	if _, ok := ctx.Deadline(); ok {
		return ctx, func() {}
	}
	t := p.cfg.RPCTimeout
	if t == 0 {
		t = defaultRPCTimeout
	}
	return context.WithTimeout(ctx, t)
}

// ensureConnected reconnects if libvirtd dropped us, bounded by the caller's
// context and without allowing two connection attempts at once.
//
// The deadline matters as much here as on the RPCs it guards: a socket can
// accept and then stall during libvirt's protocol handshake, and a synchronous
// dial would block the reconcile worker just as effectively as a stalled RPC.
//
// One attempt runs at a time, so a burst of reconciles against a slow
// hypervisor produces one connection attempt rather than one per machine. An
// attempt ends when the last caller waiting on it gives up (abandonDial), or
// when its own limit runs out (attemptLimit) however many callers are still
// waiting; either way the next call dials afresh. The abandoned attempt's TCP
// or TLS connect may still finish in the background, bounded by DialTimeout,
// and its socket is closed on arrival.
//
// Connected means no reconnect is under way, go-libvirt says so, and the socket
// it was given is alive. go-libvirt can report a dead socket as connected for
// good (PET-67), and trusting IsConnected alone would then fail every call until
// a restart.
//
// The in-flight reconnect is checked first, and a caller that finds one joins it
// without consulting the client at all. While a reconnect recovers from the
// wedge, IsConnected still says true and the new socket is already alive, so
// only p.dial shows the handshake has not finished; a caller that went by the
// other two would send RPCs before the connection was open. Checking it first
// also means the client is only ever asked IsConnected under p.mu with no
// ConnectToURI running on it: go-libvirt reads and writes its disconnected
// channel without a lock, so asking during a reconnect is a data race.
//
// Every reconnect dials on a fresh client, never the old one. Reusing a client
// races go-libvirt's disconnect watcher for its previous socket
// (waitAndDisconnect), which may not even have started yet: it reads the
// client's socket and disconnected channel without a lock, could end up
// watching the new socket alongside the new watcher, and two watchers closing
// one channel panic the process. IsConnected being false does not rule that
// out: after a handshake that failed at once it is false only because the
// channel started closed, with that handshake's watcher possibly still
// unscheduled. A fresh client shares none of that state; the old one is
// dropped, and its watcher only ever sees the old, dead socket. The cost is
// one allocation per reconnect, of a client that is dead anyway.
func (p *Provider) ensureConnected(ctx context.Context) error {
	p.mu.Lock()
	if p.closed {
		p.mu.Unlock()
		return errProviderClosed
	}
	var stale net.Conn
	if p.dial == nil {
		lv := p.client()
		if lv.IsConnected() && !p.dialer.socketLost() {
			p.mu.Unlock()
			return nil
		}
		a := &dialAttempt{done: make(chan struct{})}
		p.dial = a
		// Here, under p.mu and before the goroutine starts -- not inside it. A
		// caller can abandon this attempt as soon as p.mu is released; a
		// beginAttempt that ran after that would wipe the abandonment.
		stale = p.dialer.beginAttempt()
		// Waiters keep an attempt alive, and go-libvirt's handshake has no
		// deadline of its own. Without this limit, callers that overlap -- each
		// joining before the last gives up -- would hold a stalled handshake
		// open for as long as reconciles keep coming.
		limit := time.AfterFunc(p.attemptLimit(), func() { p.endAttempt(a) })
		target := lv
		if p.newClient != nil {
			target = p.newClient()
		}
		go func() {
			err := target.ConnectToURI(p.uri)
			// Housekeeping, not correctness: a limit that fires after this finds
			// p.dial no longer a and does nothing. Stopping it just frees the timer.
			limit.Stop()
			p.mu.Lock()
			// A reconnect that finished after Close is closed at once rather
			// than installed: nothing would ever close it otherwise.
			closedMeanwhile := err == nil && p.closed
			if closedMeanwhile {
				err = errProviderClosed
			} else if err == nil {
				// Attempts never overlap and this one has finished, so the
				// dialer's socket is this attempt's -- or nil, if it was
				// abandoned after its handshake (abandonDial's table).
				p.lvMu.Lock()
				p.lv, p.lvConn = target, p.dialer.current()
				p.lvMu.Unlock()
			}
			a.err = err
			p.dial = nil
			p.mu.Unlock()
			if closedMeanwhile {
				p.recycle()
			}
			close(a.done)
		}()
	}
	a := p.dial
	a.waiters++
	p.mu.Unlock()
	// The previous connection's socket: go-libvirt stops reading a socket the
	// daemon dropped, but does not close it.
	closeDetached(stale)

	select {
	case <-ctx.Done():
		p.abandonDial(a)
		return fmt.Errorf("libvirt: connecting to %q: %w", p.uri, ctx.Err())
	case <-a.done:
		p.mu.Lock()
		err := a.err
		p.mu.Unlock()
		if err != nil {
			return fmt.Errorf("libvirt: reconnecting to %q: %w", p.uri, err)
		}
		return nil
	}
}

// attemptLimit bounds one reconnect the way New bounds the first connect: the
// dial gets DialTimeout, and the handshake after it gets RPCTimeout.
func (p *Provider) attemptLimit() time.Duration {
	dial, rpc := p.cfg.DialTimeout, p.cfg.RPCTimeout
	if dial == 0 {
		dial = defaultConnectTimeout
	}
	if rpc == 0 {
		rpc = defaultRPCTimeout
	}
	return dial + rpc
}

// abandonDial withdraws one caller from attempt a, and abandons the attempt if
// it is still in flight and nobody is left waiting on it.
//
// Left running with nobody waiting, a stalled attempt keeps p.dial claimed and
// every later call joins it. Abandoning it makes the dial fail -- now, or as
// soon as its socket arrives (trackingDialer) -- so ConnectToURI returns, the
// goroutine clears p.dial, and the next call dials afresh.
//
//	when the caller gives up                      | action
//	----------------------------------------------+-------------------------------
//	its attempt is in flight, nobody else waiting | abandon it
//	its attempt is in flight, others waiting      | none; the last to leave does,
//	                                              |   or the attempt's limit
//	its attempt has finished, and failed          | none; nothing is held
//	its attempt has finished, and succeeded       | none; the connection is healthy
//	a newer attempt is in flight                  | none; it belongs to other callers
//
// The check and the abandonment both happen under p.mu, and a new attempt only
// begins under p.mu with p.dial nil, so the abandonment cannot land on a newer
// attempt. p.dial still equals a for a moment after ConnectToURI returns, until
// the goroutine takes p.mu; an attempt that succeeded in that moment is treated
// as in flight and its connection closed. Callers waiting on it are told it
// succeeded, and their next RPC fails on the closed socket -- one failed call,
// then a redial.
//
// go-libvirt never reports that close (PET-67, digitalocean/go-libvirt#297).
// Its ConnectToURI replaces its disconnected channel only after the handshake
// succeeds, so a socket closed between those two statements -- by this, by
// recycle, or by the daemon -- is a disconnect it never reports, and IsConnected
// stays true. Detaching marks the socket dead in trackingDialer, and
// ensureConnected checks that as well as IsConnected, so the next call redials
// -- on a fresh client -- instead of failing on the dead socket until a restart.
func (p *Provider) abandonDial(a *dialAttempt) {
	p.mu.Lock()
	a.waiters--
	var c net.Conn
	if a.waiters == 0 {
		c = p.abandonLocked(a)
	}
	p.mu.Unlock()
	closeDetached(c)
}

// endAttempt abandons attempt a when its limit runs out, waiting callers or not.
func (p *Provider) endAttempt(a *dialAttempt) {
	p.mu.Lock()
	c := p.abandonLocked(a)
	p.mu.Unlock()
	closeDetached(c)
}

// abandonLocked abandons attempt a if it is still the one in flight, returning
// its socket for the caller to close once p.mu is released. p.mu must be held.
func (p *Provider) abandonLocked(a *dialAttempt) net.Conn {
	if p.dial != a {
		return nil
	}
	return p.dialer.abandonAttempt()
}

// closeDetached closes a socket detached from the dialer, in the background.
// Closing a TLS connection sends a close-notify alert, which can block for up to
// five seconds on a peer that has stopped reading -- the very peer a socket is
// usually abandoned for. Nobody needs to wait for that: not a caller that has
// already run out of time, not New past its deadline, not a Dial whose attempt
// is being abandoned, and not anyone holding p.mu.
func closeDetached(c net.Conn) {
	if c != nil {
		go func() { _ = c.Close() }()
	}
}

// recycle drops the connection so RPCs parked on a stalled daemon are released.
//
// go-libvirt registers a callback for every in-flight call and the goroutine
// behind it blocks until the daemon answers. Without this, a daemon that accepts
// connections but never replies would leak one goroutine and one callback per
// timeout, per machine, growing without bound for as long as the controller
// runs. Dropping the connection fails those calls immediately; ensureConnected
// redials on the next use.
//
// recycle drops whichever socket is current. Close uses it, and so does a
// reconnect that finishes after Close; an RPC that timed out uses recycleConn,
// which drops only the socket its client was using.
func (p *Provider) recycle() {
	// Tolerates a zero Provider so the call wrappers can be exercised without a
	// connection, and so a timeout during construction cannot panic.
	if p == nil || p.dialer == nil {
		return
	}
	// Force-close, never Disconnect. Disconnect sends a ProcConnectClose RPC and
	// waits for the reply -- from the daemon that has already stopped replying,
	// which is the only reason this is being called. It would block forever and
	// the parked RPC it was meant to release would stay parked.
	p.dialer.forceClose()
}

// recycleConn drops socket c, the one a timed-out RPC's client was using, if it
// is still the dialer's current socket; otherwise it does nothing. The close
// runs in the background. See trackingDialer.release for the table.
//
//	when the RPC times out, its socket c          | action
//	----------------------------------------------+-------------------------------
//	is still current                              | drop it, releasing the RPC
//	was replaced by a reconnect                   | none: the reconnect closed it,
//	                                              |   which released the RPC
//	was detached, and a reconnect is in flight    | none: the new socket is that
//	                                              |   reconnect's handshake
//	was nil (detached before its client was       | none: nothing to name
//	  installed)                                  |
//
// The RPC is sent on the client noted with c (see connection), so the socket
// dropped is the one it was sent on. The exception is a Provider whose
// newClient is nil, which the fakes in tests use: it reconnects its one client
// on a new socket, and an RPC noted before that would not be released here.
// Production always builds a fresh client per reconnect.
func (p *Provider) recycleConn(c net.Conn) {
	if p == nil || p.dialer == nil {
		return
	}
	p.dialer.release(c)
}

// connection returns the installed client and the socket it was installed on,
// read together, for call and call2: the RPC is sent on that client, and a
// timeout hands that socket to recycleConn. Tolerates a nil Provider.
func (p *Provider) connection() (client, net.Conn) {
	if p == nil {
		return nil, nil
	}
	p.lvMu.RLock()
	defer p.lvMu.RUnlock()
	return p.lv, p.lvConn
}

// Name implements providers.MachineProvider.
func (p *Provider) Name() string { return "libvirt" }

// StoragePoolFor implements providers.MachineProvider, resolving the pool the
// way lookupPoolNamed does for Create.
func (p *Provider) StoragePoolFor(requested string) string {
	if requested != "" {
		return requested
	}
	return p.cfg.StoragePool
}

// rootVolumeName and cidataVolumeName derive a machine's volume names from its
// backend name, which is already globally unique. Both are pure functions of the
// name so that teardown can find them without a domain to consult -- the whole
// reason a crashed Create does not orphan a disk.
func rootVolumeName(machineName string) string { return machineName + ".qcow2" }

func cidataVolumeName(machineName string) string { return machineName + "-cidata.iso" }

// partitionOwnedDisks splits a domain's disks into the ones this provider
// created and the ones it did not.
//
// Deletion is keyed on the deterministic names Create uses rather than on
// whatever the domain has attached, so a volume an operator added by hand is
// never destroyed by a HydraMachine deletion.
func partitionOwnedDisks(machineName string, disks []diskSource) (ours, foreign []diskSource) {
	owned := map[string]struct{}{
		rootVolumeName(machineName):   {},
		cidataVolumeName(machineName): {},
	}
	for _, d := range disks {
		// The file name, not the whole path. Create names volumes deterministically
		// from the machine name; where the pool put them is the pool's business and
		// is not something ownership should depend on.
		if _, ok := owned[filepath.Base(d.path)]; ok {
			ours = append(ours, d)
			continue
		}
		foreign = append(foreign, d)
	}
	return ours, foreign
}

// Create implements providers.MachineProvider.
//
// Idempotent on spec.Name, as the interface requires: an existing domain with
// that name is returned rather than a second one being defined.
func (p *Provider) Create(ctx context.Context, spec providers.MachineSpec) (*providers.MachineState, error) {
	ctx, cancel, err := p.begin(ctx)
	if err != nil {
		return nil, err
	}
	defer cancel()

	// Idempotency, and more than a lookup. Every interruption point below leaves
	// a different partial state, and each one has to be recoverable:
	//
	//   volume created, domain not defined  -> adopt the volume
	//   domain defined, never started       -> check its root ports, start it
	//   domain started                      -> return it
	//
	// The middle case is the subtle one: a defined-but-inactive domain adopted
	// without being started would be polled forever, because nothing else in the
	// reconcile loop ever attempts a start.
	dom, err := call(ctx, p, func(lv client) (golibvirt.Domain, error) {
		return lv.DomainLookupByName(spec.Name)
	})
	switch {
	case err == nil:
		if startErr := p.ensureRunning(ctx, dom); startErr != nil {
			return nil, startErr
		}
		return p.stateOf(ctx, dom)
	case errors.Is(err, context.Canceled), errors.Is(err, context.DeadlineExceeded):
		return nil, err
	case !isNotFound(err):
		return nil, fmt.Errorf("libvirt: looking up domain %q: %w", spec.Name, err)
	}

	// The cluster's pool when it named one, the manager's flag otherwise.
	pool, err := p.lookupPoolNamed(ctx, spec.StoragePool)
	if err != nil {
		return nil, err
	}

	backingPath, err := p.resolveBackingPath(ctx, pool, spec.Image)
	if err != nil {
		return nil, err
	}

	volName := rootVolumeName(spec.Name)
	_, err = call(ctx, p, func(lv client) (golibvirt.StorageVol, error) {
		return lv.StorageVolCreateXML(pool, volumeXML(volName, backingPath, spec.DiskBytes), 0)
	})
	if err != nil && !isAlreadyExists(err) {
		return nil, fmt.Errorf("libvirt: creating volume %q: %w", volName, err)
	}
	// An already-existing volume is a previous attempt's, adopted rather than
	// treated as fatal. Without this, a crash between volume creation and domain
	// definition would make every subsequent retry fail identically forever.

	cidataVol, err := p.ensureCloudInitVolume(ctx, pool, spec)
	if err != nil {
		_ = p.deleteVolume(ctx, pool.Name, volName)
		return nil, err
	}

	// Roll back both volumes so a failure here does not leave disks that
	// FindByName cannot see. A crash in this window is recovered by
	// DeleteByName, which removes them even when no domain exists.
	// These were just created in the configured pool, so that is the right
	// place to look -- unlike deletion, which must consult the domain.
	rollback := func() {
		_ = p.deleteVolume(ctx, pool.Name, volName)
		if cidataVol != "" {
			_ = p.deleteVolume(ctx, pool.Name, cidataVol)
		}
	}

	// The domain references its disks by path, not by pool and volume, so the
	// volumes just created have to be resolved to paths first. domainXML explains
	// why that indirection is load-bearing rather than incidental.
	rootPath, err := p.volumePath(ctx, pool, volName)
	if err != nil {
		rollback()
		return nil, err
	}
	var cidataPath string
	if cidataVol != "" {
		if cidataPath, err = p.volumePath(ctx, pool, cidataVol); err != nil {
			rollback()
			return nil, err
		}
	}

	// Resolve rather than create. The cluster-level check owns this network's
	// existence, and machine creation is already gated on that check having
	// passed -- so a machine that gets this far and finds no network has hit a
	// real fault, not a race worth papering over by creating one here.
	//
	// Held from resolving the bridge until the domain is defined, the same lock
	// DeleteNetwork holds from its scan to its destroy (PET-41). Without it a
	// teardown could find no domain on the network between the two, remove it,
	// and leave this machine defined against a bridge that no longer exists.
	var unlock func()
	if spec.ManagedNetwork != nil {
		if unlock, err = p.lockNetwork(ctx, spec.ManagedNetwork.Name); err != nil {
			rollback()
			return nil, err
		}
		bridge, nErr := p.resolveNetwork(ctx, *spec.ManagedNetwork)
		if nErr != nil {
			unlock()
			rollback()
			return nil, nErr
		}
		spec.Networks = append(spec.Networks, providers.Network{Name: bridge})
	}

	dom, err = call(ctx, p, func(lv client) (golibvirt.Domain, error) {
		return lv.DomainDefineXML(domainXML(spec, rootPath, cidataPath))
	})
	if unlock != nil {
		unlock()
	}
	if err != nil {
		rollback()
		return nil, fmt.Errorf("libvirt: defining domain %q: %w", spec.Name, err)
	}
	// Recorded before the first start, and not rolled back on failure: the
	// domain is defined either way, and a retry adopts it by name. The caller
	// then finds no owner recorded -- which is what a domain made before owners
	// existed looks like too -- and records it then (PET-76).
	if spec.OwnerUID != "" {
		if err := p.setOwner(ctx, dom, spec.OwnerUID); err != nil {
			return nil, err
		}
	}
	if err := p.ensureRunning(ctx, dom); err != nil {
		return nil, err
	}
	return p.stateOf(ctx, dom)
}

// ensureCloudInitVolume renders the machine's bootstrap data into a NoCloud
// image and uploads it as a volume, returning the volume name.
//
// Returns an empty name when there is no bootstrap data, which is the
// no-Cluster-API case: the machine boots its base image and configures nothing.
func (p *Provider) ensureCloudInitVolume(ctx context.Context, pool golibvirt.StoragePool, spec providers.MachineSpec) (string, error) {
	if len(spec.BootstrapData) == 0 {
		return "", nil
	}

	// InstanceID is the backend name rather than anything per-boot. cloud-init
	// remembers the last instance id it saw and re-runs per-instance modules when
	// it changes -- so a value that varied would re-run the kubeadm join on every
	// restart of the machine.
	iso, err := cloudinit.ISO(cloudinit.Metadata{
		InstanceID: spec.Name,
		Hostname:   spec.Hostname,
	}, spec.BootstrapData)
	if err != nil {
		if errors.Is(err, cloudinit.ErrInvalid) {
			// Bad bootstrap data cannot be fixed by retrying, and a machine created
			// without its cloud-init would come up unconfigured and never join.
			return "", fmt.Errorf("%w: libvirt: rendering cloud-init for %q: %v", providers.ErrTerminal, spec.Name, err)
		}
		// Everything else here is the environment, not the input: staging the
		// image needs a writable temporary directory, and a full or unmounted one
		// fails now and succeeds later. Reporting that as terminal would raise a
		// condition an operator or MachineHealthCheck may remediate on.
		return "", fmt.Errorf("libvirt: rendering cloud-init for %q: %w", spec.Name, err)
	}

	volName := cidataVolumeName(spec.Name)
	vol, err := p.createCloudInitVolume(ctx, pool, volName, int64(len(iso)))
	if err != nil {
		return "", err
	}

	if err := callVoid(ctx, p, func(lv client) error {
		return lv.StorageVolUpload(vol, bytes.NewReader(iso), 0, uint64(len(iso)), 0)
	}); err != nil {
		// A half-written image is worse than none: cloud-init would find a
		// corrupt filesystem and the machine would boot unconfigured with nothing
		// obviously wrong. Remove it so the next attempt starts clean.
		_ = p.deleteVolume(ctx, pool.Name, volName)
		return "", fmt.Errorf("libvirt: uploading cloud-init image %q: %w", volName, err)
	}
	return volName, nil
}

// createCloudInitVolume allocates the image volume, replacing any leftover.
//
// This deliberately does NOT adopt an existing volume, which is the opposite of
// how the root disk is handled, and the difference matters. A leftover root disk
// is a valid copy-on-write clone that a previous attempt made; a leftover
// cloud-init image is by definition from an attempt that failed before defining
// a domain, so it may be truncated -- and a truncated ISO is exactly the failure
// that boots a machine which configures nothing and looks fine.
func (p *Provider) createCloudInitVolume(ctx context.Context, pool golibvirt.StoragePool, volName string, size int64) (golibvirt.StorageVol, error) {
	vol, err := call(ctx, p, func(lv client) (golibvirt.StorageVol, error) {
		return lv.StorageVolCreateXML(pool, rawVolumeXML(volName, size), 0)
	})
	if err == nil {
		return vol, nil
	}
	if !isAlreadyExists(err) {
		return golibvirt.StorageVol{}, fmt.Errorf("libvirt: creating cloud-init volume %q: %w", volName, err)
	}

	if err := p.deleteVolume(ctx, pool.Name, volName); err != nil {
		return golibvirt.StorageVol{}, fmt.Errorf("libvirt: replacing a leftover cloud-init volume %q: %w", volName, err)
	}
	vol, err = call(ctx, p, func(lv client) (golibvirt.StorageVol, error) {
		return lv.StorageVolCreateXML(pool, rawVolumeXML(volName, size), 0)
	})
	if err != nil {
		return golibvirt.StorageVol{}, fmt.Errorf("libvirt: recreating cloud-init volume %q: %w", volName, err)
	}
	return vol, nil
}

// ensureRunning starts a domain that is defined but not active, once its
// root ports pass startVerified's check, and marks it to start with the host.
//
// Autostart is what brings a machine back after the hypervisor reboots. Nothing
// else does: libvirt-guests restarts only what it saved, and only when the host
// is configured to, and the controller never starts a machine it has already
// recorded. Without it, every VM on a rebooted host stays off until someone
// notices (PET-62).
//
// It is set after the start, never before, so it inherits the guard: a domain
// startVerified refused is left without it, and a host reboot cannot start what
// Create would not. And it is set on every pass through here, the adopt path
// included, so a failure is retried rather than forgotten: Create returns the
// error, no providerID is recorded, and the next reconcile adopts the running
// domain and sets it again.
//
// Unlike deleteDomain, nothing here tolerates libvirt's invalid-operation
// refusal, and that is deliberate. It means the domain is transient -- running
// but undefined, which only an operator makes -- and a transient domain cannot
// come back after a reboot at all, so adopting it as a machine would be a lie.
// It stays retryable rather than terminal because the fix is the operator's and
// is quick: once the domain is defined again, the next reconcile sets autostart
// and the machine is recorded.
func (p *Provider) ensureRunning(ctx context.Context, dom golibvirt.Domain) error {
	if err := startVerified(dom.Name, p.startStepsFor(ctx, dom)); err != nil {
		return err
	}
	if err := callVoid(ctx, p, func(lv client) error { return lv.DomainSetAutostart(dom, 1) }); err != nil {
		return fmt.Errorf("libvirt: setting autostart on domain %q: %w", dom.Name, err)
	}
	return nil
}

func (p *Provider) startStepsFor(ctx context.Context, dom golibvirt.Domain) startSteps {
	return startSteps{
		isActive: func() (bool, error) {
			active, err := call(ctx, p, func(lv client) (int32, error) { return lv.DomainIsActive(dom) })
			return active == 1, err
		},
		readXML: func() (string, error) {
			return call(ctx, p, func(lv client) (string, error) {
				return lv.DomainGetXMLDesc(dom, golibvirt.DomainXMLInactive)
			})
		},
		start: func() error { return callVoid(ctx, p, func(lv client) error { return lv.DomainCreate(dom) }) },
	}
}

// startSteps are the three RPCs starting a domain takes. They are funcs so the
// order of check and start can be tested without a libvirt.
type startSteps struct {
	isActive func() (bool, error)
	readXML  func() (string, error)
	start    func() error
}

// startVerified starts a domain that is not running, but only after reading
// back what libvirt stored and finding no pcie-root-port with hotplug on.
//
// domainXML declares enough ports for every device it knows about. But when
// they run out, libvirt does not fail: it quietly adds ports of its own, with
// hotplug on, and the device behind one can come up missing in the guest (see
// rootPorts). That happens only if some libvirt version adds a PCIe device
// pcieDeviceCount does not count, beyond the spares.
//
// Both of Create's paths come through here, and the adopt path matters as much
// as the fresh one: an attempt that defined the domain and then lost the
// connection during the read-back leaves a domain nobody has checked, and the
// next reconcile adopts it.
//
// A refused domain is left exactly as it is, defined and never started, with
// its volumes. Nothing here undefines or deletes. Reclaiming it is Delete's job,
// which finds it by name, and a cleanup on this path would need its own
// ordering and its own context to be safe on the very failures that bring it
// here.
//
// Hotplug-on ports are terminal: the same spec renders the same XML, so a retry
// would read back the same domain. A failed read-back is not, and fails closed.
// An already-running domain is left alone; there is nothing left to prevent.
func startVerified(name string, s startSteps) error {
	active, err := s.isActive()
	if err != nil {
		return fmt.Errorf("libvirt: checking whether domain %q is active: %w", name, err)
	}
	if active {
		return nil
	}
	desc, err := s.readXML()
	if err != nil {
		return fmt.Errorf("libvirt: reading back domain XML for %q: %w", name, err)
	}
	bad, err := hotplugRootPorts(desc)
	if err != nil {
		return fmt.Errorf("libvirt: reading back domain XML for %q: %w", name, err)
	}
	if len(bad) > 0 {
		return fmt.Errorf("%w: libvirt: not starting domain %q: %d pcie-root-port(s) have hotplug on (index %s), "+
			"so libvirt attached a PCIe device beyond the ports declared for it",
			providers.ErrTerminal, name, len(bad), strings.Join(bad, ", "))
	}
	if err := s.start(); err != nil {
		return fmt.Errorf("libvirt: starting domain %q: %w", name, err)
	}
	return nil
}

// lookupPoolNamed resolves a pool by name, falling back to the configured
// default when the name is empty.
//
// The name is a parameter rather than always the configured pool for two
// reasons: deletion must target the pool a domain was actually built in rather
// than whatever is configured now, and creation must honour the pool the
// machine's cluster asked for.
//
// A pool that does not exist is configuration-shaped, not transient: retrying
// will never conjure it. Classifying it as terminal is what makes the difference
// between an operator seeing ProvisioningFailed and watching
// ProvisioningFailedRetrying scroll past forever.
func (p *Provider) lookupPoolNamed(ctx context.Context, name string) (golibvirt.StoragePool, error) {
	if name == "" {
		name = p.cfg.StoragePool
	}
	if name == "" {
		// Neither the object nor the manager named one. Terminal, and worded so
		// the reader knows both places to look -- New deliberately no longer
		// refuses to start over this, so this is where it surfaces.
		return golibvirt.StoragePool{}, fmt.Errorf(
			"%w: libvirt: no storage pool named by the HydraCluster and none configured with --libvirt-storage-pool",
			providers.ErrTerminal)
	}
	pool, err := call(ctx, p, func(lv client) (golibvirt.StoragePool, error) {
		return lv.StoragePoolLookupByName(name)
	})
	if err != nil {
		if isNotFound(err) {
			return golibvirt.StoragePool{}, fmt.Errorf("%w: libvirt: storage pool %q does not exist",
				providers.ErrTerminal, name)
		}
		return golibvirt.StoragePool{}, fmt.Errorf("libvirt: storage pool %q: %w", name, err)
	}
	return pool, nil
}

// resolveBackingPath turns the requested image into a backing-store path.
//
// The previous version ignored spec.Image entirely and used the process-wide
// BaseImage for every machine, so a per-machine image request was silently
// discarded. It also passed a volume *name* where libvirt expects a *path*.
func (p *Provider) resolveBackingPath(ctx context.Context, pool golibvirt.StoragePool, img providers.Image) (string, error) {
	// A URL-only image must be rejected BEFORE any default is applied. Falling
	// through would substitute the default and silently boot an image the caller
	// never asked for -- an admitted request producing the wrong machine, which
	// is worse than a clear rejection.
	//
	// Errors here name pool.Name, the pool actually queried, and not the
	// configured one. The two differ whenever a HydraCluster names its own pool,
	// and reporting the wrong one sends an operator to a resource that was never
	// involved. deleteVolume already had to learn this.
	if img.Name == "" && img.URL != "" {
		return "", fmt.Errorf("%w: libvirt: image %q must already exist in pool %q; fetching by URL is not implemented",
			providers.ErrTerminal, img.URL, pool.Name)
	}

	name := img.Name
	if name == "" {
		name = p.cfg.BaseImage
	}
	if name == "" {
		return "", fmt.Errorf("%w: libvirt: no image specified and no default base image configured", providers.ErrTerminal)
	}

	vol, err := call(ctx, p, func(lv client) (golibvirt.StorageVol, error) {
		return lv.StorageVolLookupByName(pool, name)
	})
	if err != nil {
		if isNotFound(err) {
			return "", fmt.Errorf("%w: libvirt: image %q not found in pool %q", providers.ErrTerminal, name, pool.Name)
		}
		return "", fmt.Errorf("libvirt: looking up image %q: %w", name, err)
	}
	path, err := call(ctx, p, func(lv client) (string, error) { return lv.StorageVolGetPath(vol) })
	if err != nil {
		return "", fmt.Errorf("libvirt: resolving path for image %q: %w", name, err)
	}
	return path, nil
}

// volumePath returns a volume's absolute path on the host.
//
// Unlike resolveBackingPath, a missing volume here is not a configuration error
// worth reporting terminally: the caller created this volume moments ago, so its
// absence is a genuine backend fault and retrying is the right response.
func (p *Provider) volumePath(ctx context.Context, pool golibvirt.StoragePool, volName string) (string, error) {
	vol, err := call(ctx, p, func(lv client) (golibvirt.StorageVol, error) {
		return lv.StorageVolLookupByName(pool, volName)
	})
	if err != nil {
		return "", fmt.Errorf("libvirt: looking up volume %q in pool %q: %w", volName, pool.Name, err)
	}
	path, err := call(ctx, p, func(lv client) (string, error) { return lv.StorageVolGetPath(vol) })
	if err != nil {
		return "", fmt.Errorf("libvirt: resolving path for volume %q: %w", volName, err)
	}
	return path, nil
}

// subnetParts splits a CIDR into the gateway address and the netmask libvirt
// wants, taking the first host address for the gateway the way libvirt's own
// networks do.
func subnetParts(cidr string) (gateway, netmask string, err error) {
	ip, ipnet, err := net.ParseCIDR(cidr)
	if err != nil {
		return "", "", fmt.Errorf("%w: libvirt: subnet %q is not valid CIDR: %v",
			providers.ErrTerminal, cidr, err)
	}
	if ip.To4() == nil {
		return "", "", fmt.Errorf("%w: libvirt: subnet %q is not IPv4", providers.ErrTerminal, cidr)
	}
	// /31 and /32 are rejected rather than merely checked for a gateway address.
	// A /31 does contain a second address, so a containment check passes and the
	// network renders fine -- and then holds the gateway and nothing else, so no
	// machine can ever be given an address on it. A network that builds cleanly
	// and cannot be used is worse than one that is refused.
	ones, bits := ipnet.Mask.Size()
	if bits-ones < 2 {
		return "", "", fmt.Errorf("%w: libvirt: subnet %q leaves no addresses for machines after the gateway",
			providers.ErrTerminal, cidr)
	}
	base := ipnet.IP.To4()
	gw := make(net.IP, len(base))
	copy(gw, base)
	gw[3]++
	return gw.String(), net.IP(ipnet.Mask).String(), nil
}

// ensureNetwork creates the cluster's managed network if it is absent, and
// verifies it if it is not.
//
// Verification rather than reconciliation, deliberately. Naming an existing
// network adopts it, and an operator who built that network chose its
// addressing for reasons this provider cannot see. Quietly rewriting it would
// renumber every machine already attached; saying the declaration and the
// network disagree leaves them to decide which is wrong.
//
// Returns the bridge name, which is what machines are actually attached to.
func (p *Provider) ensureNetwork(ctx context.Context, spec providers.ManagedNetwork) (string, error) {
	return p.attachableNetwork(ctx, spec, true)
}

// resolveNetwork is ensureNetwork for machine creation: it verifies and starts
// an existing network, but never defines one.
//
// Defining the network is the cluster-level check's job, and machine creation
// is gated on that check having passed. A network missing by the time a machine
// is created was removed after the check, so the right answer is an error the
// next cluster check repairs, not a second creation path that bypasses the gate.
// Transient rather than terminal for the same reason.
func (p *Provider) resolveNetwork(ctx context.Context, spec providers.ManagedNetwork) (string, error) {
	return p.attachableNetwork(ctx, spec, false)
}

// attachableNetwork is ensureNetwork and resolveNetwork, which differ only in
// whether an absent network is defined or reported.
func (p *Provider) attachableNetwork(ctx context.Context, spec providers.ManagedNetwork, define bool) (string, error) {
	gateway, netmask, err := subnetParts(spec.Subnet)
	if err != nil {
		return "", err
	}
	existing, err := call(ctx, p, func(lv client) (golibvirt.Network, error) {
		return lv.NetworkLookupByName(spec.Name)
	})
	if err != nil {
		if !isNotFound(err) {
			return "", fmt.Errorf("libvirt: looking up network %q: %w", spec.Name, err)
		}
		if !define {
			return "", fmt.Errorf("libvirt: managed network %q does not exist; "+
				"the HydraCluster check creates it, and this machine waits for that", spec.Name)
		}
		return p.createNetwork(ctx, spec, gateway, netmask)
	}
	return p.verifyNetwork(ctx, existing, spec, gateway, netmask)
}

func (p *Provider) createNetwork(ctx context.Context, spec providers.ManagedNetwork, gateway, netmask string) (string, error) {
	doc, err := networkXML(spec, gateway, netmask)
	if err != nil {
		return "", err
	}
	created, err := call(ctx, p, func(lv client) (golibvirt.Network, error) {
		return lv.NetworkDefineXML(doc)
	})
	if err != nil {
		return "", fmt.Errorf("libvirt: defining network %q: %w", spec.Name, err)
	}
	// Nothing is rolled back if the steps below fail, because they do not need
	// to be: a network that is defined but not started is found by the next
	// reconcile, and bringUp is reached from the verify path too. That is the
	// difference between resumable and abandoned -- an earlier version reported
	// "an operator must start this" for a network it had just defined itself.
	if err := p.bringUp(ctx, created, spec.Name); err != nil {
		return "", err
	}
	return p.networkBridge(ctx, created, spec.Name)
}

// bringUp starts a network if it is not running and makes sure it comes back
// after a reboot.
//
// Both steps run every time, deliberately. Autostart in particular is only
// reachable once the network is up, so setting it once at creation means a
// failure there is silently forgotten -- the next reconcile finds a running
// network, is satisfied, and the host reboots months later into a cluster whose
// machines all have dead interfaces. Setting it on every pass costs one call.
//
// Starting a network the cluster declares is not the same liberty as rewriting
// its addressing. A declared network that is stopped makes the cluster unusable
// and starting it destroys nothing, so this ensures rather than reports --
// unlike the address and range checks in verifyNetwork, which refuse to touch
// what an operator configured.
func (p *Provider) bringUp(ctx context.Context, n golibvirt.Network, name string) error {
	active, err := call(ctx, p, func(lv client) (int32, error) { return lv.NetworkIsActive(n) })
	if err != nil {
		return fmt.Errorf("libvirt: checking whether network %q is running: %w", name, err)
	}
	if active == 0 {
		if err := callVoid(ctx, p, func(lv client) error { return lv.NetworkCreate(n) }); err != nil {
			// Something else can start the network between the check above and
			// this call. libvirt then reports operation-invalid ("network is
			// already active"), not already-exists, and the same code covers
			// faults that are real. So ask again rather than guess from the code:
			// running is the state this was after.
			again, aErr := call(ctx, p, func(lv client) (int32, error) { return lv.NetworkIsActive(n) })
			if aErr != nil || again != 1 {
				return fmt.Errorf("libvirt: starting network %q: %w", name, err)
			}
		}
	}
	if err := callVoid(ctx, p, func(lv client) error { return lv.NetworkSetAutostart(n, 1) }); err != nil {
		return fmt.Errorf("libvirt: setting autostart on network %q: %w", name, err)
	}
	return nil
}

func (p *Provider) verifyNetwork(ctx context.Context, n golibvirt.Network, spec providers.ManagedNetwork, gateway, netmask string) (string, error) {
	desc, err := call(ctx, p, func(lv client) (string, error) { return lv.NetworkGetXMLDesc(n, 0) })
	if err != nil {
		return "", fmt.Errorf("libvirt: reading network %q: %w", spec.Name, err)
	}
	var parsed networkDef
	if err := xml.Unmarshal([]byte(desc), &parsed); err != nil {
		return "", fmt.Errorf("libvirt: parsing network %q: %w", spec.Name, err)
	}

	// Terminal, all of it: none of these can become true by waiting, and a
	// machine attached to a network that is not the one declared would get an
	// address from a range the endpoint was chosen to avoid.
	//
	// The forward mode is checked for the same reason it is set on creation, and
	// adopting is where it matters most: a nat network whose addressing happens
	// to match would pass every other check here and then produce a cluster
	// whose API server the management controllers cannot dial. The cluster would
	// come up and be unmanageable, which is a far worse outcome than being told
	// the network is the wrong kind.
	if parsed.Forward.Mode != netForwardOpen {
		return "", fmt.Errorf("%w: libvirt: network %q has forward mode %q, but Hydra needs \"open\" -- other modes block the inbound connections the management cluster makes to a workload cluster's API server",
			providers.ErrTerminal, spec.Name, parsed.Forward.Mode)
	}
	if parsed.IP.Address != gateway || parsed.IP.Netmask != netmask {
		return "", fmt.Errorf("%w: libvirt: network %q is %s/%s, but the cluster declares %s (gateway %s)",
			providers.ErrTerminal, spec.Name, parsed.IP.Address, parsed.IP.Netmask, spec.Subnet, gateway)
	}
	if parsed.IP.DHCP == nil {
		return "", fmt.Errorf("%w: libvirt: network %q hands out no addresses, but the cluster declares a DHCP range",
			providers.ErrTerminal, spec.Name)
	}
	if parsed.IP.DHCP.Range.Start != spec.DHCPStart || parsed.IP.DHCP.Range.End != spec.DHCPEnd {
		return "", fmt.Errorf("%w: libvirt: network %q hands out %s-%s, but the cluster declares %s-%s; an endpoint chosen outside the declared range may be inside the real one",
			providers.ErrTerminal, spec.Name,
			parsed.IP.DHCP.Range.Start, parsed.IP.DHCP.Range.End, spec.DHCPStart, spec.DHCPEnd)
	}

	// Addressing is verified; liveness is ensured. See bringUp.
	if err := p.bringUp(ctx, n, spec.Name); err != nil {
		return "", err
	}
	return p.networkBridge(ctx, n, spec.Name)
}

// networkBridge reads back the bridge libvirt chose, which is the name machines
// are attached by.
func (p *Provider) networkBridge(ctx context.Context, n golibvirt.Network, name string) (string, error) {
	desc, err := call(ctx, p, func(lv client) (string, error) { return lv.NetworkGetXMLDesc(n, 0) })
	if err != nil {
		return "", fmt.Errorf("libvirt: reading network %q: %w", name, err)
	}
	var parsed networkDef
	if err := xml.Unmarshal([]byte(desc), &parsed); err != nil {
		return "", fmt.Errorf("libvirt: parsing network %q: %w", name, err)
	}
	if parsed.Bridge.Name == "" {
		return "", fmt.Errorf("libvirt: network %q reports no bridge to attach machines to", name)
	}
	return parsed.Bridge.Name, nil
}

// DeleteNetwork implements providers.MachineProvider (PET-41).
//
// Three checks stand between a cluster's deletion and a network going away, and
// each one can only leave a network behind, never take the wrong one:
//
//   - the definition must carry Hydra's owner record, naming this owner's ID.
//     A network Hydra adopted has none, nor does one made before records
//     existed, and those are never removed;
//   - no domain on the host, running or not, may reference it, either by the
//     network's name or by its bridge -- which is how Hydra's own machines
//     attach, so libvirt's count of a network's connections does not see them;
//   - and it is undefined before it is stopped. Undefined, a running network is
//     transient and dies with the destroy; stopped first, a reconcile racing
//     this could find it defined and start it again.
func (p *Provider) DeleteNetwork(ctx context.Context, name string, owner providers.NetworkOwner) error {
	ctx, cancel, err := p.begin(ctx)
	if err != nil {
		return err
	}
	defer cancel()
	// No machine can be between resolving this network and defining its domain,
	// and no cluster can be ensuring it, while the scan below runs and the
	// network is removed. See Create and EnsureInfrastructure.
	unlock, err := p.lockNetwork(ctx, name)
	if err != nil {
		return err
	}
	defer unlock()

	n, err := call(ctx, p, func(lv client) (golibvirt.Network, error) { return lv.NetworkLookupByName(name) })
	if err != nil {
		if isNotFound(err) {
			return nil
		}
		return fmt.Errorf("libvirt: looking up network %q: %w", name, err)
	}
	// The persistent definition, which is where the record was written and the
	// copy that survives a restart. A network an earlier attempt undefined and
	// then failed to stop has none; libvirt 12.0.0 answers with its running
	// definition anyway, but fall back to that explicitly rather than read a
	// failure as gone while it still runs.
	desc, err := call(ctx, p, func(lv client) (string, error) {
		return lv.NetworkGetXMLDesc(n, uint32(golibvirt.NetworkXMLInactive))
	})
	if err != nil {
		desc, err = call(ctx, p, func(lv client) (string, error) { return lv.NetworkGetXMLDesc(n, 0) })
	}
	if err != nil {
		if isNotFound(err) {
			return nil
		}
		return fmt.Errorf("libvirt: reading network %q: %w", name, err)
	}
	var def networkDef
	if err := xml.Unmarshal([]byte(desc), &def); err != nil {
		return fmt.Errorf("libvirt: parsing network %q: %w", name, err)
	}
	switch {
	case def.Metadata == nil || def.Metadata.Owner == nil:
		return fmt.Errorf("%w: libvirt network %q records no owner -- adopted, or made before owners were recorded",
			providers.ErrNetworkNotOwned, name)
	case owner.ID == "" || def.Metadata.Owner.ID != owner.ID || def.Metadata.Owner.Cluster != owner.Cluster:
		// The cluster too, not the ID alone. The ID lives in an annotation, so
		// requiring both means a copied ID is only honoured by an object of the
		// same namespace and name -- which is what a moved cluster is.
		return fmt.Errorf("%w: libvirt network %q records owner %q (%s), not %q (%s)",
			providers.ErrNetworkNotOwned, name, def.Metadata.Owner.ID, def.Metadata.Owner.Cluster, owner.ID, owner.Cluster)
	}

	bridge := def.Bridge.Name
	if bridge == "" {
		// libvirt names the bridge when it defines a network, so this should not
		// happen. Hydra's machines attach by bridge, so a scan without one could
		// not see them: take the running definition's, and refuse without one.
		if bridge, err = p.networkBridge(ctx, n, name); err != nil {
			return fmt.Errorf("%w: libvirt network %q: no bridge to check for machines: %v",
				providers.ErrNetworkInUse, name, err)
		}
	}
	users, err := p.domainsReferencing(ctx, name, bridge)
	if err != nil {
		return err
	}
	if len(users) > 0 {
		return fmt.Errorf("%w: libvirt network %q is referenced by %s", providers.ErrNetworkInUse, name, strings.Join(users, ", "))
	}

	if err := callVoid(ctx, p, func(lv client) error { return lv.NetworkUndefine(n) }); err != nil &&
		!isNotFound(err) && !isInvalidState(err) {
		// Invalid state: already undefined by an earlier attempt whose destroy
		// then failed, so it is running and transient ("can't undefine transient
		// network", libvirt 12.0.0). The destroy below finishes it.
		return fmt.Errorf("libvirt: undefining network %q: %w", name, err)
	}
	if err := callVoid(ctx, p, func(lv client) error { return lv.NetworkDestroy(n) }); err != nil &&
		!isNotFound(err) && !isInvalidState(err) {
		// Not found: already gone. Invalid state: it was not running, and once
		// undefined an inactive network no longer exists either.
		return fmt.Errorf("libvirt: stopping network %q: %w", name, err)
	}
	return nil
}

// networkLocks serialises, per hypervisor and network, attaching a new machine
// to a managed network, and ensuring it, with removing it (PET-41). All three
// happen in this one manager process -- its cluster and machine controllers --
// so a process lock is the whole of the coordination needed.
//
// Keyed by the daemon's own hostname, not by any address this provider was
// configured with: one host can be reached as an IP and as a name, through two
// providers, and both must take the same lock. Two distinct hosts sharing a
// hostname only share a lock, which serialises them needlessly but harmlessly.
var networkLocks sync.Map // string -> chan struct{}, a one-slot semaphore

// lockNetwork takes the lock for a network on this provider's hypervisor and
// returns the function that releases it.
//
// A one-slot channel rather than a mutex, so that waiting for the lock gives up
// with the caller's context: whoever holds it is bounded by its RPC deadlines,
// but a reconcile cancelled behind it should not have to wait those out.
func (p *Provider) lockNetwork(ctx context.Context, name string) (func(), error) {
	host, err := p.hostIdentity(ctx)
	if err != nil {
		return nil, err
	}
	v, _ := networkLocks.LoadOrStore(host+"/"+name, make(chan struct{}, 1))
	sem := v.(chan struct{})
	select {
	case sem <- struct{}{}:
		return func() { <-sem }, nil
	case <-ctx.Done():
		return nil, fmt.Errorf("libvirt: waiting for managed network %q: %w", name, ctx.Err())
	}
}

// hostIdentity is the daemon's hostname, asked once per provider. A host does
// not change its name under a running connection in any way that matters
// here, and a provider is replaced when its hypervisor changes.
func (p *Provider) hostIdentity(ctx context.Context) (string, error) {
	p.mu.Lock()
	host := p.host
	p.mu.Unlock()
	if host != "" {
		return host, nil
	}
	host, err := call(ctx, p, func(lv client) (string, error) { return lv.ConnectGetHostname() })
	if err != nil {
		return "", fmt.Errorf("libvirt: asking the hypervisor its hostname: %w", err)
	}
	if host == "" {
		return "", fmt.Errorf("libvirt: the hypervisor reports an empty hostname")
	}
	p.mu.Lock()
	p.host = host
	p.mu.Unlock()
	return host, nil
}

// domainsReferencing names every domain on the host whose definition -- live or
// persistent, the two can differ -- has an interface on the network or its
// bridge. Every domain, not only Hydra's: a guest an operator attached by hand
// loses its network just the same.
func (p *Provider) domainsReferencing(ctx context.Context, network, bridge string) ([]string, error) {
	doms, _, err := call2(ctx, p, func(lv client) ([]golibvirt.Domain, uint32, error) {
		return lv.ConnectListAllDomains(1, 0)
	})
	if err != nil {
		return nil, fmt.Errorf("libvirt: listing domains: %w", err)
	}
	var users []string
	for _, dom := range doms {
		for _, flags := range []golibvirt.DomainXMLFlags{0, golibvirt.DomainXMLInactive} {
			desc, err := call(ctx, p, func(lv client) (string, error) { return lv.DomainGetXMLDesc(dom, flags) })
			if err != nil {
				if isNotFound(err) {
					break // undefined since the list: it references nothing now
				}
				return nil, fmt.Errorf("libvirt: reading domain %q: %w", dom.Name, err)
			}
			var d domainIfacesDef
			if err := xml.Unmarshal([]byte(desc), &d); err != nil {
				return nil, fmt.Errorf("libvirt: parsing domain %q: %w", dom.Name, err)
			}
			if d.references(network, bridge) {
				users = append(users, dom.Name)
				break
			}
		}
	}
	return users, nil
}

// EnsureInfrastructure implements providers.MachineProvider.
//
// Two things are worth checking and nothing else is: the pool exists and is
// running, and the base image is a volume inside it. Those are exactly the
// absences that make every machine in the cluster fail, and both are one RPC.
func (p *Provider) EnsureInfrastructure(ctx context.Context, spec providers.InfrastructureSpec) error {
	ctx, cancel, err := p.begin(ctx)
	if err != nil {
		return err
	}
	defer cancel()

	pool, err := p.lookupPoolNamed(ctx, spec.StoragePool)
	if err != nil {
		return err
	}

	// Defined but not running is its own failure, and a distinct one: the pool
	// resolves, so a lookup succeeds, but every volume operation against it
	// fails. Without this check that surfaces as a confusing per-machine error.
	active, err := call(ctx, p, func(lv client) (int32, error) { return lv.StoragePoolIsActive(pool) })
	if err != nil {
		return fmt.Errorf("libvirt: checking whether storage pool %q is active: %w", pool.Name, err)
	}
	if active != 1 {
		// Deliberately NOT terminal, unlike a pool that does not exist. An
		// inactive pool is closer to an unreachable hypervisor: `virsh
		// pool-start`, or autostart after a libvirt restart, fixes it, and the
		// next attempt then succeeds. Terminal is the signal this codebase
		// reserves for configuration that will not fix itself, and using it here
		// would invite an operator or a MachineHealthCheck to act on something
		// about to come good on its own.
		return fmt.Errorf("libvirt: storage pool %q exists but is not running", pool.Name)
	}

	// Before the image check, not after it: the image section below returns
	// early when the cluster named no image, and a managed network is not
	// contingent on there being one.
	if spec.ManagedNetwork != nil {
		// Under the lock DeleteNetwork holds, so a cluster that shares the network
		// does not start or verify it inside another cluster's teardown and go on
		// reporting Ready for a network that is about to be removed.
		unlock, err := p.lockNetwork(ctx, spec.ManagedNetwork.Name)
		if err != nil {
			return err
		}
		_, err = p.ensureNetwork(ctx, *spec.ManagedNetwork)
		unlock()
		if err != nil {
			return err
		}
	}

	// Only check the image when the cluster actually named one.
	//
	// A zero Image here means the HydraCluster set no default, which is a
	// supported arrangement: its machines name their own. Falling through to
	// resolveBackingPath would substitute the manager's --libvirt-base-image and
	// then demand that volume exist *inside this cluster's pool* -- gating a
	// perfectly valid cluster on an image nobody asked it to use. Machine
	// reconciliation refuses a machine whose image resolves to nothing anywhere,
	// which is where that belongs.
	if spec.Image == (providers.Image{}) {
		return nil
	}

	// resolveBackingPath already classifies a missing image as terminal, and
	// rejects a URL-only image the backend cannot fetch. Reusing it means the
	// cluster-level check and the per-machine one cannot disagree.
	if _, err := p.resolveBackingPath(ctx, pool, spec.Image); err != nil {
		return err
	}
	return nil
}

// Get implements providers.MachineProvider.
func (p *Provider) Get(ctx context.Context, id string) (*providers.MachineState, error) {
	ctx, cancel, err := p.begin(ctx)
	if err != nil {
		return nil, err
	}
	defer cancel()

	dom, err := p.lookupByUUID(ctx, id)
	if err != nil {
		return nil, err
	}
	return p.stateOf(ctx, dom)
}

// FindByName implements providers.MachineProvider.
//
// Used when a machine exists but its providerID was never persisted, so the
// name is the only handle the controller has left.
func (p *Provider) FindByName(ctx context.Context, name string) (*providers.MachineState, error) {
	ctx, cancel, err := p.begin(ctx)
	if err != nil {
		return nil, err
	}
	defer cancel()

	dom, err := call(ctx, p, func(lv client) (golibvirt.Domain, error) {
		return lv.DomainLookupByName(name)
	})
	if err != nil {
		if isNotFound(err) {
			return nil, providers.ErrNotFound
		}
		return nil, fmt.Errorf("libvirt: looking up domain %q: %w", name, err)
	}
	return p.stateOf(ctx, dom)
}

// ClaimOwner implements providers.MachineProvider.
//
// libvirt cannot compare and set domain metadata in one call, so this reads,
// compares and then writes. Two management clusters claiming one domain in the
// same instant could both pass the comparison; anything slower than that sees
// the first claim and is refused. Each management cluster runs one manager, and
// `clusterctl move` pauses the source before the target can reconcile.
func (p *Provider) ClaimOwner(ctx context.Context, id, from, to string) error {
	ctx, cancel, err := p.begin(ctx)
	if err != nil {
		return err
	}
	defer cancel()

	dom, err := p.lookupByUUID(ctx, id)
	if err != nil {
		return err
	}
	current, err := p.ownerOf(ctx, dom)
	if err != nil {
		return err
	}
	if current != from {
		return fmt.Errorf("%w: libvirt domain %q records owner %q, not %q",
			providers.ErrOwnerMismatch, dom.Name, current, from)
	}
	return p.setOwner(ctx, dom, to)
}

// ownerOf reads the owner recorded in the domain's metadata, or "" when none
// is: a domain defined before owners were recorded.
//
// The persistent definition is read, not the running one. Owners are written
// there (see setOwner), and that is the copy that survives a restart.
func (p *Provider) ownerOf(ctx context.Context, dom golibvirt.Domain) (string, error) {
	doc, err := call(ctx, p, func(lv client) (string, error) {
		return lv.DomainGetMetadata(dom, int32(golibvirt.DomainMetadataElement),
			golibvirt.OptString{ownerNamespace}, golibvirt.DomainAffectConfig)
	})
	if err != nil {
		if isNoMetadata(err) {
			return "", nil
		}
		if isInvalidState(err) {
			// A transient domain has no persistent definition to keep a record
			// in. Hydra defines every domain persistently, so this one was made
			// some other way, or its definition was removed by hand while it ran
			// (`virsh undefine`); say so rather than retry a read that cannot
			// work. Defining it again from its running XML recovers it.
			return "", fmt.Errorf("%w: libvirt domain %q has no persistent definition to record an owner in "+
				"(made outside Hydra, or undefined while running): %v",
				providers.ErrTerminal, dom.Name, err)
		}
		return "", fmt.Errorf("libvirt: reading the owner of domain %q: %w", dom.Name, err)
	}
	var rec ownerDef
	if err := xml.Unmarshal([]byte(doc), &rec); err != nil || rec.UID == "" {
		// Something wrote our namespace with content we did not. Guessing an
		// owner from it would be guessing who may delete the domain.
		return "", fmt.Errorf("%w: libvirt domain %q has an unreadable owner record %q",
			providers.ErrTerminal, dom.Name, doc)
	}
	return rec.UID, nil
}

// setOwner records uid as the domain's owner in its persistent definition.
// Only the persistent one: a running domain's live copy is discarded at its
// next restart, and a record that can vanish is no record.
func (p *Provider) setOwner(ctx context.Context, dom golibvirt.Domain, uid string) error {
	doc, err := xml.Marshal(ownerDef{UID: uid})
	if err != nil {
		return fmt.Errorf("libvirt: encoding the owner of domain %q: %w", dom.Name, err)
	}
	if err := callVoid(ctx, p, func(lv client) error {
		return lv.DomainSetMetadata(dom, int32(golibvirt.DomainMetadataElement),
			golibvirt.OptString{string(doc)}, golibvirt.OptString{ownerKey},
			golibvirt.OptString{ownerNamespace}, golibvirt.DomainAffectConfig)
	}); err != nil {
		return fmt.Errorf("libvirt: recording the owner of domain %q: %w", dom.Name, err)
	}
	return nil
}

// Delete implements providers.MachineProvider.
//
// Deleting an absent machine succeeds: teardown is retried, and the second
// attempt finding nothing is the desired end state.
//
// Order matters. Storage is removed BEFORE the domain is undefined, because the
// domain is the only handle by which a retry can find the volume again. Undefining
// first and then failing on storage would orphan the qcow2 permanently -- the next
// attempt looks up the UUID, finds nothing, and returns success while the disk
// stays on the host forever.
func (p *Provider) Delete(ctx context.Context, id string) error {
	ctx, cancel, err := p.begin(ctx)
	if err != nil {
		return err
	}
	defer cancel()

	dom, err := p.lookupByUUID(ctx, id)
	if err != nil {
		if errors.Is(err, providers.ErrNotFound) {
			return nil
		}
		return err
	}
	return p.deleteDomain(ctx, dom)
}

// DeleteByName implements providers.MachineProvider.
func (p *Provider) DeleteByName(ctx context.Context, name, storagePool string) error {
	ctx, cancel, err := p.begin(ctx)
	if err != nil {
		return err
	}
	defer cancel()

	dom, err := call(ctx, p, func(lv client) (golibvirt.Domain, error) {
		return lv.DomainLookupByName(name)
	})
	if storagePool == "" {
		storagePool = p.cfg.StoragePool
	}
	switch {
	case err == nil:
		// Then sweep as well. Reclaiming through the domain can find nothing
		// while a volume is still reachable -- the domain undefined underneath
		// the teardown, or its disk's directory owned by no pool any more -- and
		// a caller that reached this by name has no ID-based delete followed by
		// a sweep to catch it.
		if err := p.deleteDomain(ctx, dom); err != nil {
			return err
		}
		return p.sweepLeftovers(ctx, name, storagePool)
	case errors.Is(err, context.Canceled), errors.Is(err, context.DeadlineExceeded):
		return err
	case !isNotFound(err):
		return fmt.Errorf("libvirt: looking up domain %q: %w", name, err)
	}
	// No domain. Create can leave volumes behind if it crashes after
	// StorageVolCreateXML and before DomainDefineXML; FindByName would report
	// not-found and the controller would release the finalizer. Removing them
	// here closes that window.
	// Search every pool, not just the configured one. Create can leave a
	// volume-only partial in pool A, and if the controller is redeployed against
	// pool B before deletion, looking only in B reports success and releases the
	// finalizer while the disk stays orphaned in A. The volume names are derived
	// from the object UID, so they are unambiguous wherever they turn up.
	//
	// Both volumes are swept, not just the root disk. Create allocates the
	// cloud-init image between the two, so a crash in that window leaves exactly
	// the ISO behind -- and a sweep that only knew about the qcow2 would report
	// success and orphan it.
	//
	//
	// The machine's own pool is the one a leftover could be in. When the caller
	// does not know it, the pool Create would have used is the configured one.
	return p.sweepLeftovers(ctx, name, storagePool)
}

// sweepLeftovers removes a domain-less machine's volumes from every pool that
// can hold them.
//
// The machine's own pool, ownPool, is where Create put its volumes: the
// controller records it before the first Create. It is asked directly, by
// name first, so a stopped own pool is reported by name even if the list
// fails. If it is in the list too it is asked again there, so its last answer
// comes after the list like every other pool's, and a definition changed in
// between -- re-pointed at another target and back -- cannot settle it.
//
//	own pool                                    result
//	StoragePoolLookupByName: no such pool       let go: undefined, nothing reachable through libvirt
//	                                            can delete what it held; if it is defined again,
//	                                            the next sweep looks there again
//	lookup fails otherwise                      keep
//	each volume, by reclaimFromPool:
//	  gone (deleted, or not there)              next volume
//	  not running                               keep, naming the pool: start it or undefine it
//	  vanished or re-defined since the lookup   keep; the retry looks it up again
//	  anything else                             keep
//	in the list (whether or not already asked)  asked again through the listed handle, with the
//	                                            rules above
//
// The other pools are swept after, from one list of every pool, and they are
// best effort in one direction only: a leftover there could only exist if the
// pool configuration changed between a Create and a crash, so a pool that
// cannot be searched -- its lookup answers that it is not running, or that it
// vanished since the list -- is skipped (logged at V(1);
// the controller sweeps after every deletion, and failing on those would hold
// every machine on the host in Deleting over a pool that may have nothing to
// do with Hydra). A list or lookup that fails outright still fails the call,
// and so does a delete that fails with ANY code, those two included: the
// lookup had found the leftover, so it is known to be there. The skip is for a
// pool that could not be searched from its first lookup: one that answered a
// lookup and then could not answer the next changed during the sweep, and
// keeps. That is a retry, not a guarantee -- the retry finds it stopped from
// the start and skips it unless it is back -- so it only stops a pool changing
// under one sweep from settling that sweep.
//
// The other pools are swept even when the own pool keeps, so what can be
// reclaimed now is, and the own pool's reason is what the call returns.
func (p *Provider) sweepLeftovers(ctx context.Context, name, ownPool string) error {
	vols := []string{rootVolumeName(name), cidataVolumeName(name)}
	var ownErr error
	if ownPool != "" {
		if ownErr = p.sweepOwnPool(ctx, ownPool, vols); isContextErr(ownErr) {
			return ownErr
		}
	}

	pools, _, err := call2(ctx, p, func(lv client) ([]golibvirt.StoragePool, uint32, error) {
		return lv.ConnectListAllStoragePools(1, 0)
	})
	if err != nil {
		if isContextErr(err) {
			return err
		}
		// Do not settle for the own pool. A domain-less partial can be in a pool
		// that is no longer configured, and reporting success would let the
		// controller release the finalizer over it.
		return errors.Join(ownErr, fmt.Errorf("libvirt: listing storage pools to sweep %q: %w", name, err))
	}
	for _, pool := range pools {
		if pool.Name == ownPool {
			if ownErr != nil {
				continue
			}
			// Asked again, through the listed handle, even when the lookup by
			// name already answered: the definition may have changed in
			// between -- re-pointed at another target and back, or let go as
			// undefined and defined again -- and the pool's last answer has to
			// come after the list, like every other pool's. Its own pool's
			// rules apply, never the skip for someone else's.
			if ownErr = p.sweepOwnHandle(ctx, pool, vols); isContextErr(ownErr) {
				return ownErr
			}
			continue
		}
		// answered: a lookup in this pool has already been answered -- the
		// volume was there and is deleted, or the pool ran and did not hold
		// it. A pool that answered and then cannot be searched changed during
		// the sweep; that keeps, for a retry, rather than skipping a volume
		// that may be there. The retry finds it stopped from the start and
		// skips it like any idle pool unless it has come back: the skip is a
		// policy for other pools, and this only stops a pool changing under
		// one sweep from settling it.
		answered := false
		for _, volName := range vols {
			err := p.reclaimFromPool(ctx, pool, volName)
			if err == nil {
				answered = true
				continue
			}
			if isContextErr(err) {
				return err
			}
			if poolUnsearchable(err) && !answered {
				// Once per pool, at V(1): every deletion sweeps, so an Info line
				// would repeat for each idle pool on the host forever.
				logf.FromContext(ctx).V(1).Info("Skipping a storage pool the leftover sweep cannot search",
					"pool", pool.Name, "machine", name, "machinePool", ownPool, "reason", err.Error())
				break
			}
			return errors.Join(ownErr, fmt.Errorf("libvirt: %w", err))
		}
	}
	return ownErr
}

// sweepOwnPool is sweepLeftovers' first answer for the machine's own pool,
// looked up by name. nil means its volumes are gone from it, or it is not
// defined and was let go.
func (p *Provider) sweepOwnPool(ctx context.Context, ownPool string, vols []string) error {
	pool, err := call(ctx, p, func(lv client) (golibvirt.StoragePool, error) {
		return lv.StoragePoolLookupByName(ownPool)
	})
	switch {
	case err == nil:
	case isContextErr(err):
		return err
	case isNoStoragePool(err):
		return nil
	default:
		return fmt.Errorf("libvirt: looking up storage pool %q to sweep %q: %w", ownPool, vols[0], err)
	}
	return p.sweepOwnHandle(ctx, pool, vols)
}

// sweepOwnHandle asks the machine's own pool, through a handle already taken,
// for each of its volumes, with the own pool's rules: stopped, vanished, or
// any other failure keeps.
func (p *Provider) sweepOwnHandle(ctx context.Context, pool golibvirt.StoragePool, vols []string) error {
	ownPool := pool.Name
	for _, volName := range vols {
		err := p.reclaimFromPool(ctx, pool, volName)
		switch {
		case err == nil:
		case isContextErr(err):
			return err
		case poolStopped(err):
			return fmt.Errorf("libvirt: storage pool %q, where %q would be, is not running; "+
				"start it so teardown can finish, or undefine it to abandon what it holds: %w", ownPool, volName, err)
		default:
			return fmt.Errorf("libvirt: %w", err)
		}
	}
	return nil
}

// StoragePoolHoldsNone implements providers.MachineProvider.
//
// True only on proof: the pool is not defined, or it runs and answers "no such
// volume" for both names. A stopped pool cannot answer for its contents, and
// one that vanishes or is re-defined between the two calls has answered
// nothing, so both are false, not errors. Errors are failures to ask.
func (p *Provider) StoragePoolHoldsNone(ctx context.Context, poolName, name string) (bool, error) {
	ctx, cancel, err := p.begin(ctx)
	if err != nil {
		return false, err
	}
	defer cancel()

	pool, err := call(ctx, p, func(lv client) (golibvirt.StoragePool, error) {
		return lv.StoragePoolLookupByName(poolName)
	})
	switch {
	case err == nil:
	case isNoStoragePool(err):
		return true, nil
	case isContextErr(err):
		return false, err
	default:
		return false, fmt.Errorf("libvirt: looking up storage pool %q: %w", poolName, err)
	}
	for _, volName := range []string{rootVolumeName(name), cidataVolumeName(name)} {
		_, err := call(ctx, p, func(lv client) (golibvirt.StorageVol, error) {
			return lv.StorageVolLookupByName(pool, volName)
		})
		switch {
		case err == nil:
			return false, nil
		case isNoStorageVol(err):
		case isInvalidState(err), isNoStoragePool(err):
			return false, nil
		case isContextErr(err):
			return false, err
		default:
			return false, fmt.Errorf("libvirt: looking up volume %q in storage pool %q: %w", volName, poolName, err)
		}
	}
	return true, nil
}

func (p *Provider) deleteDomain(ctx context.Context, dom golibvirt.Domain) error {
	// A running domain must be stopped before its disk can be removed. A stopped
	// one reports an invalid-state error here, which is expected rather than fatal.
	if err := callVoid(ctx, p, func(lv client) error { return lv.DomainDestroy(dom) }); err != nil &&
		!isNotFound(err) && !isInvalidState(err) {
		return fmt.Errorf("libvirt: destroying domain %q: %w", dom.Name, err)
	}

	// Then autostart, before any storage. The domain is undefined only at the
	// very end, after its volumes, and a teardown that fails between the two is
	// retried with the domain still defined. A host reboot in that gap would
	// start it again: a machine Cluster API has deleted, booting, and its
	// kubelet rejoining as a Node. Cleared, the worst a reboot can do is nothing.
	//
	// After the destroy, not before. libvirt changes autostart under a domain
	// job, and a guest whose QEMU monitor is hung -- the kind a health check
	// deletes -- can hold that job past this call's deadline on every retry.
	// The destroy kills QEMU without waiting for the job, so after it nothing
	// is left to hold one. The cost is a single RPC with the domain stopped and
	// still marked to autostart.
	//
	// Fail closed, except where there is nothing to clear. A domain that is gone
	// has none, and a transient one -- running but undefined, which only an
	// operator makes -- cannot have it; libvirt refuses that as an invalid
	// operation. Any other failure stops the teardown before a volume is
	// touched, and the retry destroys (a no-op by then) and clears again.
	if err := callVoid(ctx, p, func(lv client) error { return lv.DomainSetAutostart(dom, 0) }); err != nil &&
		!isNotFound(err) && !isInvalidState(err) {
		return fmt.Errorf("libvirt: clearing autostart on domain %q: %w", dom.Name, err)
	}

	// Resolve the disk from the domain itself rather than from current config.
	// The configured pool can change between the machine being created and being
	// deleted -- a redeploy with a different --libvirt-storage-pool is enough --
	// and looking in the new pool would report the volume absent, undefine the
	// domain, and strand the real disk in the old pool with nothing left pointing
	// at it. The domain records absolute paths, so deleteVolumeByPath resolves
	// each one back to whichever pool really holds it.
	disks, err := p.diskSourcesOf(ctx, dom)
	if err != nil {
		return err
	}
	// Every volume THIS PROVIDER created, not every volume attached.
	//
	// Two failure modes pull in opposite directions here. Reclaiming only the
	// first disk would leave a machine's cloud-init ISO orphaned, since a machine
	// with bootstrap data has two. Reclaiming every pool-backed disk would
	// destroy a data volume an operator attached out of band -- unrecoverably,
	// and on an operation they asked for on a different object.
	//
	// Matching the deterministic names Create uses satisfies both: the two
	// volumes Hydra made are removed, and anything else is merely detached when
	// the domain is undefined.
	ours, foreign := partitionOwnedDisks(dom.Name, disks)
	for _, d := range foreign {
		// Worth saying out loud. An operator who attached this expects it to
		// survive, and an operator who did not needs to know it was left behind.
		logf.FromContext(ctx).Info("Leaving a volume this provider did not create",
			"domain", dom.Name, "path", d.path)
	}
	for _, d := range ours {
		if err := p.deleteVolumeByPath(ctx, d.path); err != nil {
			return err
		}
	}

	const flags = golibvirt.DomainUndefineSnapshotsMetadata | golibvirt.DomainUndefineNvram
	if err := callVoid(ctx, p, func(lv client) error { return lv.DomainUndefineFlags(dom, flags) }); err != nil &&
		!isNotFound(err) {
		return fmt.Errorf("libvirt: undefining domain %q: %w", dom.Name, err)
	}
	return nil
}

// diskSource is one file-backed disk attached to a domain, named by its
// absolute path on the host.
//
// A path rather than a pool and volume name because that is what the domain XML
// carries -- see domainXML -- and because it makes reclamation exact: libvirt
// can find the volume that owns a path without anything having to guess which
// pool it lives in.
type diskSource struct {
	path string
}

// diskSourcesOf reads every file-backed disk out of a domain's own XML.
//
// Returns an empty slice when the domain has no such disk, which is not an
// error: there is simply nothing for this provider to reclaim.
func (p *Provider) diskSourcesOf(ctx context.Context, dom golibvirt.Domain) ([]diskSource, error) {
	desc, err := call(ctx, p, func(lv client) (string, error) {
		return lv.DomainGetXMLDesc(dom, 0)
	})
	if err != nil {
		if isNotFound(err) {
			return nil, nil
		}
		return nil, fmt.Errorf("libvirt: reading domain XML for %q: %w", dom.Name, err)
	}

	var parsed domainDef
	if err := xml.Unmarshal([]byte(desc), &parsed); err != nil {
		return nil, fmt.Errorf("libvirt: parsing domain XML for %q: %w", dom.Name, err)
	}

	var out []diskSource
	for _, d := range parsed.Devices.Disks {
		if d.Source.File == "" {
			// A disk with no file source is nothing this provider created: a
			// network-backed disk, or a CD-ROM with no medium inserted.
			continue
		}
		out = append(out, diskSource{path: d.Source.File})
	}
	return out, nil
}

// deleteVolumeByPath removes the volume a domain's disk points at, or proves
// it is gone, by asking the pool that owns the disk's directory.
//
// Not libvirt's path index (StorageVolLookupByPath). That searches only
// running pools, so a volume in a stopped pool reads as not found -- exactly
// like one that is gone -- and telling the two apart took a second list of the
// stopped pools and a second look by path. Every one of those snapshots could
// miss a pool that changed state between them (PET-58 went through eight
// review rounds of such windows). Asking the owning pool by name gets one
// answer that says which it is: libvirt 12.0.0, observed on hardware for
// PET-59, answers "operation invalid" for any name in a stopped pool, present
// or not, and "no such volume" only from a running pool that does not hold it.
//
// "Keep" means return an error: the domain stays defined, the finalizer stays,
// and Delete is retried.
//
//	every defined pool, one list (running and stopped together)  result
//	the list fails                                               keep
//	a pool cannot be ruled out (poolsOwningDir)                  keep
//	no pool keeps its volumes in the disk's directory            gone
//	pools that do: each one asked by reclaimFromPool             delete where found; keep if any keeps
//
// "Gone" with no owning pool covers two cases that look identical: the volume
// was deleted (an earlier attempt that then failed to undefine), or it is in no
// pool libvirt knows -- a pool undefined with its files left behind. Nothing
// reachable through libvirt can delete that file now, and an undefined pool may
// never come back, so keeping the domain for it would wait with no defined end.
// A pool undefined at the moment of the list and defined again a moment later
// is indistinguishable from that, and is let go the same way.
//
// The directory match is a string comparison after filepath.Clean, which is
// how libvirt itself matches a path to a dir-like pool: it does not resolve
// symlinks either. A pool re-defined under another spelling of the same
// directory (a symlink, a bind mount) would not match, and its volumes were
// never reachable by the path the domain records. Domains name the path
// StorageVolGetPath returned at Create, which is the pool's target plus the
// volume name, so a pool that is not re-defined always matches.
func (p *Provider) deleteVolumeByPath(ctx context.Context, volPath string) error {
	owners, err := p.poolsOwningDir(ctx, filepath.Dir(volPath))
	if err != nil {
		if isContextErr(err) {
			return err
		}
		return fmt.Errorf("libvirt: cannot rule out a storage pool holding the volume at %q: %w", volPath, err)
	}
	for _, pool := range owners {
		if err := p.reclaimFromPool(ctx, pool, filepath.Base(volPath)); err != nil {
			if isContextErr(err) {
				return err
			}
			if poolStopped(err) {
				return fmt.Errorf("libvirt: storage pool %q, which holds %q, is not running; "+
					"keeping the domain until it is so its disks can be reclaimed: %w", pool.Name, volPath, err)
			}
			return fmt.Errorf("libvirt: reclaiming volume at %q: %w", volPath, err)
		}
	}
	return nil
}

// poolsOwningDir returns every defined pool, running or stopped, whose target
// directory is dir, from a single list. A pool's XML is readable whether or not
// it runs, which is what makes its directory knowable when its volumes are not.
//
// Any pool that cannot be ruled out fails the call, because not knowing is not
// proof: a pool whose XML cannot be read or parsed -- including one undefined
// since the list was taken, since undefine-then-define is an ordinary way to
// edit a pool and it may be back in a moment, holding the disk -- and a pool
// that names no directory at all. That costs a retry.
//
// The one exception is a pool whose volumes are never host paths
// (networkPoolTypes). It cannot hold a disk a domain names by file, and failing
// on it would hold up every deletion on the host over a pool that cannot be
// involved.
func (p *Provider) poolsOwningDir(ctx context.Context, dir string) ([]golibvirt.StoragePool, error) {
	// Flags 0: running and stopped pools in one answer, so no pool can fall
	// between two lists by changing state.
	pools, _, err := call2(ctx, p, func(lv client) ([]golibvirt.StoragePool, uint32, error) {
		return lv.ConnectListAllStoragePools(1, 0)
	})
	if err != nil {
		if isContextErr(err) {
			return nil, err
		}
		return nil, fmt.Errorf("listing storage pools: %w", err)
	}
	var out []golibvirt.StoragePool
	for _, pool := range pools {
		desc, err := call(ctx, p, func(lv client) (string, error) { return lv.StoragePoolGetXMLDesc(pool, 0) })
		if err != nil {
			if isContextErr(err) {
				return nil, err
			}
			return nil, fmt.Errorf("reading storage pool %q: %w", pool.Name, err)
		}
		var def poolDef
		if err := xml.Unmarshal([]byte(desc), &def); err != nil {
			return nil, fmt.Errorf("parsing storage pool %q: %w", pool.Name, err)
		}
		if def.Target.Path == "" {
			if networkPoolTypes[def.Type] {
				continue
			}
			return nil, fmt.Errorf("storage pool %q (type %q) defines no target path, so it cannot be ruled out",
				pool.Name, def.Type)
		}
		if filepath.Clean(def.Target.Path) == dir {
			out = append(out, pool)
		}
	}
	return out, nil
}

// networkPoolTypes are the libvirt pool types whose volumes live on a remote
// service and are addressed by protocol, never by a path on the host. A disk
// this provider created is a file the domain names by path -- a qcow2 clone
// with a backing file, or a raw ISO -- so it cannot be in one of these.
var networkPoolTypes = map[string]bool{
	"rbd":          true,
	"sheepdog":     true,
	"gluster":      true,
	"iscsi-direct": true,
}

// reclaimFromPool deletes volName from pool, or proves it is not there. nil
// means the volume is gone from that pool; an error means it may still be
// there. The libvirt error is wrapped, so callers can tell a stopped pool
// (isInvalidState) and a vanished one (isNoStoragePool) from other faults; a
// context error comes back as it is.
//
// The pool handle carries the UUID it was listed or looked up under, and
// libvirt resolves volume calls by that UUID: a pool undefined since, or
// undefined and defined again under the same name, answers "no such pool".
//
//	StorageVolLookupByName   what it means                                 result
//	found                    the volume is there                           delete it (a delete answering
//	                                                                       "no such volume" is gone too)
//	no such volume           the pool runs and does not hold it            gone
//	operation invalid        the pool is not running; libvirt says so      keep
//	                         for every name, present or not
//	no such pool             undefined, or re-defined, since the handle    keep: an edit in progress may
//	                         was taken                                     bring it back holding the disk
//	anything else            unknown                                       keep
//
// A delete that fails for any reason but "no such volume" keeps too: a pool
// stopped or undefined between the lookup and the delete leaves the volume's
// fate unknown, and "no such pool" is not proof the file is gone.
//
// Only the lookup's "operation invalid" and "no such pool" come back as an
// *unsearchablePoolError (see poolUnsearchable): the pool could not answer, and
// a caller sweeping someone else's pool may skip it. A failed delete never
// does, whatever its code, because the lookup had already found the volume.
func (p *Provider) reclaimFromPool(ctx context.Context, pool golibvirt.StoragePool, volName string) error {
	vol, err := call(ctx, p, func(lv client) (golibvirt.StorageVol, error) {
		return lv.StorageVolLookupByName(pool, volName)
	})
	switch {
	case err == nil:
	case isNoStorageVol(err):
		return nil
	case isContextErr(err):
		return err
	case isInvalidState(err), isNoStoragePool(err):
		// The pool could not be searched: it says nothing about the volume.
		return &unsearchablePoolError{pool: pool.Name, err: fmt.Errorf(
			"looking up volume %q in storage pool %q: %w", volName, pool.Name, err)}
	default:
		return fmt.Errorf("looking up volume %q in storage pool %q: %w", volName, pool.Name, err)
	}
	// From here the volume was found. A delete that fails -- even with the same
	// codes a stopped or vanished pool answers a lookup with -- is not an
	// unsearchable pool: the leftover is known to be there.
	if err := callVoid(ctx, p, func(lv client) error { return lv.StorageVolDelete(vol, 0) }); err != nil &&
		!isNoStorageVol(err) {
		if isContextErr(err) {
			return err
		}
		return fmt.Errorf("deleting volume %q from storage pool %q: %w", volName, pool.Name, err)
	}
	return nil
}

// deleteVolume removes a volume from a named pool, propagating anything that is
// not a benign "already gone".
//
// Create uses it, to roll back the volumes it just made and to replace a stale
// cloud-init image. Teardown does not: it works from the domain's disk paths
// and from the leftover sweep, whose rules deleteVolumeByPath and
// sweepLeftovers spell out.
func (p *Provider) deleteVolume(ctx context.Context, poolName, volName string) error {
	pool, err := p.lookupPoolNamed(ctx, poolName)
	if err != nil {
		// A missing pool definition does not mean the volume is gone: pools can
		// be undefined while their files remain on disk, so say so rather than
		// report success. Not ErrTerminal: a missing pool can come back, and a
		// terminal condition would invite remediation.
		// Name the pool that was actually looked up, not the configured one. After
		// a pool configuration change those differ, and reporting the wrong one
		// sends an operator to restore a pool that was never the problem.
		return fmt.Errorf("libvirt: storage pool %q is unavailable while deleting %q: %v",
			poolName, volName, err)
	}

	vol, err := call(ctx, p, func(lv client) (golibvirt.StorageVol, error) {
		return lv.StorageVolLookupByName(pool, volName)
	})
	if err != nil {
		if isNotFound(err) {
			return nil
		}
		return fmt.Errorf("libvirt: looking up volume %q: %w", volName, err)
	}

	if err := callVoid(ctx, p, func(lv client) error { return lv.StorageVolDelete(vol, 0) }); err != nil &&
		!isNotFound(err) {
		return fmt.Errorf("libvirt: deleting volume %q: %w", volName, err)
	}
	return nil
}

func (p *Provider) lookupByUUID(ctx context.Context, id string) (golibvirt.Domain, error) {
	uuid, err := parseUUID(id)
	if err != nil {
		// Signal this distinctly. A providerID like hydra://libvirt/not-a-uuid
		// satisfies the CRD and the controller's format check but can never name a
		// domain, so treating it as an ordinary failure would wedge the finalizer
		// forever. The controller falls back to deleting by name instead.
		return golibvirt.Domain{}, fmt.Errorf("%w: libvirt: %v", providers.ErrInvalidID, err)
	}
	dom, err := call(ctx, p, func(lv client) (golibvirt.Domain, error) {
		return lv.DomainLookupByUUID(uuid)
	})
	if err != nil {
		if isNotFound(err) {
			return golibvirt.Domain{}, providers.ErrNotFound
		}
		return golibvirt.Domain{}, fmt.Errorf("libvirt: looking up domain %q: %w", id, err)
	}
	return dom, nil
}

func (p *Provider) stateOf(ctx context.Context, dom golibvirt.Domain) (*providers.MachineState, error) {
	state := &providers.MachineState{ID: formatUUID(dom.UUID), Name: dom.Name}

	st, _, err := call2(ctx, p, func(lv client) (int32, int32, error) { return lv.DomainGetState(dom, 0) })
	if err != nil {
		return nil, fmt.Errorf("libvirt: domain state for %q: %w", state.ID, err)
	}
	state.Ready = golibvirt.DomainState(st) == golibvirt.DomainRunning

	if state.Owner, err = p.ownerOf(ctx, dom); err != nil {
		return nil, err
	}

	addrs, err := p.addressesOf(ctx, dom)
	if err != nil {
		return nil, err
	}
	state.Addresses = append(addrs, providers.Address{
		Type:    providers.AddressTypeHostname,
		Address: dom.Name,
	})
	return state, nil
}

// addressesOf asks the guest agent first and falls back to the DHCP lease table.
//
// Order matters: the domain XML installs a QEMU guest agent channel precisely so
// addresses can be read from inside the guest. Querying only leases -- as the
// first version did -- made that channel dead weight and meant a guest with a
// static address, or on a network libvirt does not serve DHCP for, would never
// report one.
//
// Absent addresses are not an error. A machine that has not finished booting
// simply has none yet.
func (p *Provider) addressesOf(ctx context.Context, dom golibvirt.Domain) ([]providers.Address, error) {
	for _, source := range []uint32{addrSourceAgent, addrSourceLease} {
		ifaces, err := call(ctx, p, func(lv client) ([]golibvirt.DomainInterface, error) {
			return lv.DomainInterfaceAddresses(dom, source, 0)
		})
		if err != nil {
			// A source being unavailable is ordinary -- no guest agent, no lease --
			// and the next source is tried. Cancellation is not: swallowing it would
			// report "no addresses yet" for a call that never actually completed,
			// and the contract requires cancellation to reach the caller.
			if ctx.Err() != nil {
				return nil, fmt.Errorf("libvirt: querying addresses for %q: %w", dom.Name, ctx.Err())
			}
			continue
		}
		var out []providers.Address
		for _, iface := range ifaces {
			for _, addr := range iface.Addrs {
				if !isRoutable(addr.Addr) {
					continue
				}
				out = append(out, providers.Address{
					Type:    providers.AddressTypeInternalIP,
					Address: addr.Addr,
				})
			}
		}
		if len(out) > 0 {
			return out, nil
		}
	}
	return nil, nil
}

// isRoutable rejects addresses that say nothing about how to reach a machine.
//
// The guest agent reports every interface it can see, including loopback and
// IPv6 link-local. Publishing those as InternalIP is actively harmful: the
// controller treats any IP as "addressed" and drops to a slow health interval,
// so a loopback arriving before the real NIC would freeze status at 127.0.0.1.
func isRoutable(addr string) bool {
	ip := net.ParseIP(addr)
	if ip == nil {
		return false
	}
	// IsGlobalUnicast covers this exactly: it excludes loopback, link-local,
	// multicast, unspecified and the IPv4 broadcast address, while still
	// accepting private ranges like 192.168.0.0/16 -- which is where these
	// machines actually live. The earlier hand-rolled predicate admitted
	// multicast and broadcast, and publishing either would make the controller
	// treat the machine as addressed and stop polling for a real one.
	return ip.IsGlobalUnicast()
}

// call2 is call for RPCs returning two values plus an error.
func call2[A, B any](ctx context.Context, p *Provider, fn func(lv client) (A, B, error)) (A, B, error) {
	type result struct {
		a   A
		b   B
		err error
	}
	ch := make(chan result, 1)
	lv, conn := p.connection()
	go func() {
		a, b, err := fn(lv)
		ch <- result{a, b, err}
	}()
	select {
	case <-ctx.Done():
		p.recycleConn(conn)
		var za A
		var zb B
		return za, zb, ctx.Err()
	case r := <-ch:
		return r.a, r.b, r.err
	}
}

func isAlreadyExists(err error) bool {
	var e golibvirt.Error
	if errors.As(err, &e) {
		switch golibvirt.ErrorNumber(e.Code) {
		case golibvirt.ErrStorageVolExist, golibvirt.ErrNetworkExist:
			return true
		}
	}
	return false
}

func isNotFound(err error) bool {
	var e golibvirt.Error
	if errors.As(err, &e) {
		switch golibvirt.ErrorNumber(e.Code) {
		case golibvirt.ErrNoDomain, golibvirt.ErrNoStorageVol, golibvirt.ErrNoStoragePool,
			golibvirt.ErrNoNetwork:
			return true
		}
	}
	return false
}

// isNoMetadata is a domain with nothing recorded under the namespace asked for.
func isNoMetadata(err error) bool {
	var e golibvirt.Error
	return errors.As(err, &e) && golibvirt.ErrorNumber(e.Code) == golibvirt.ErrNoDomainMetadata
}

// isNoStorageVol is the narrow not-found: the pool answered, and the volume is
// not in it. isNotFound would also accept the pool itself being gone.
func isNoStorageVol(err error) bool {
	var e golibvirt.Error
	return errors.As(err, &e) && golibvirt.ErrorNumber(e.Code) == golibvirt.ErrNoStorageVol
}

// unsearchablePoolError is a pool that could not answer whether it holds a
// volume -- it is stopped, or it was undefined or re-defined since its handle
// was taken. It wraps the libvirt error, so isInvalidState and isNoStoragePool
// still see the code.
type unsearchablePoolError struct {
	pool string
	err  error
}

func (e *unsearchablePoolError) Error() string { return e.err.Error() }
func (e *unsearchablePoolError) Unwrap() error { return e.err }

// poolUnsearchable reports an error from reclaimFromPool's lookup that says
// nothing about the volume, because the pool could not be asked.
func poolUnsearchable(err error) bool {
	var u *unsearchablePoolError
	return errors.As(err, &u)
}

// poolStopped is poolUnsearchable because the pool is not running -- the one
// case an operator fixes by starting it.
func poolStopped(err error) bool {
	return poolUnsearchable(err) && isInvalidState(err)
}

// isNoStoragePool is a pool libvirt does not know: undefined, or -- for a
// call made on a handle taken earlier, which libvirt resolves by UUID --
// re-defined since under the same name.
func isNoStoragePool(err error) bool {
	var e golibvirt.Error
	return errors.As(err, &e) && golibvirt.ErrorNumber(e.Code) == golibvirt.ErrNoStoragePool
}

// isContextErr reports a cancelled or expired context, which teardown returns
// as it is rather than wrapped, so a caller comparing it directly still sees it.
func isContextErr(err error) bool {
	return errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded)
}

func isInvalidState(err error) bool {
	var e golibvirt.Error
	if errors.As(err, &e) {
		return golibvirt.ErrorNumber(e.Code) == golibvirt.ErrOperationInvalid
	}
	return false
}
