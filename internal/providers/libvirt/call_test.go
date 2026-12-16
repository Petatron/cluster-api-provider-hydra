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

package libvirt

import (
	"context"
	"errors"
	"net"
	"os"
	"testing"
	"time"

	golibvirt "github.com/digitalocean/go-libvirt"
)

// testProvider is a Provider with no connection. recycle tolerates that, so the
// wrappers can be exercised without a hypervisor.
func testProvider() *Provider { return &Provider{} }

// The whole point of the call wrappers is that a stalled hypervisor cannot hold
// a reconcile worker forever. go-libvirt's generated API takes no context, so
// this behaviour lives entirely in these helpers and is worth testing directly.

func TestCallReturnsResultWhenFast(t *testing.T) {
	got, err := call(context.Background(), testProvider(), func(client) (int, error) { return 42, nil })
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if got != 42 {
		t.Fatalf("call() = %d, want 42", got)
	}
}

func TestCallPropagatesError(t *testing.T) {
	sentinel := errors.New("libvirt said no")
	if _, err := call(context.Background(), testProvider(), func(client) (int, error) { return 0, sentinel }); !errors.Is(err, sentinel) {
		t.Fatalf("call() error = %v, want %v", err, sentinel)
	}
}

func TestCallGivesUpWhenContextIsCancelled(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()

	released := make(chan struct{})
	_, err := call(ctx, testProvider(), func(client) (int, error) {
		<-released // a hypervisor that never answers
		return 1, nil
	})
	close(released)

	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("call() error = %v, want context.DeadlineExceeded", err)
	}
}

func TestCallVoidGivesUpWhenContextIsCancelled(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	released := make(chan struct{})
	defer close(released)

	if err := callVoid(ctx, testProvider(), func(client) error { <-released; return nil }); !errors.Is(err, context.Canceled) {
		t.Fatalf("callVoid() error = %v, want context.Canceled", err)
	}
}

func TestCall2GivesUpWhenContextIsCancelled(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	released := make(chan struct{})
	defer close(released)

	_, _, err := call2(ctx, testProvider(), func(client) (int32, int32, error) { <-released; return 0, 0, nil })
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("call2() error = %v, want context.Canceled", err)
	}
}

func TestCall2ReturnsBothValues(t *testing.T) {
	a, b, err := call2(context.Background(), testProvider(), func(client) (int32, int32, error) { return 7, 9, nil })
	if err != nil || a != 7 || b != 9 {
		t.Fatalf("call2() = (%d, %d, %v), want (7, 9, nil)", a, b, err)
	}
}

func TestWithRPCDeadlinePreservesExistingDeadline(t *testing.T) {
	p := &Provider{cfg: Config{RPCTimeout: time.Second}}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()

	got, stop := p.withRPCDeadline(ctx)
	defer stop()

	gotDeadline, ok := got.Deadline()
	if !ok {
		t.Fatal("expected the existing deadline to be kept")
	}
	want, _ := ctx.Deadline()
	if !gotDeadline.Equal(want) {
		t.Fatalf("withRPCDeadline mutated a context that already had a deadline")
	}
}

func TestWithRPCDeadlineAddsOneWhenMissing(t *testing.T) {
	p := &Provider{cfg: Config{RPCTimeout: 50 * time.Millisecond}}
	got, stop := p.withRPCDeadline(context.Background())
	defer stop()
	if _, ok := got.Deadline(); !ok {
		t.Fatal("expected a deadline on a context that had none")
	}
}

// Error classification decides whether a machine is treated as absent, as
// already-present, or as a real failure. Getting these wrong makes teardown wedge
// or makes a retry loop forever, so each mapping is pinned.
func TestErrorClassification(t *testing.T) {
	mk := func(code golibvirt.ErrorNumber) error {
		return golibvirt.Error{Code: uint32(code), Message: "synthetic"}
	}

	for _, tc := range []struct {
		name  string
		err   error
		check func(error) bool
		want  bool
	}{
		{"no domain is not-found", mk(golibvirt.ErrNoDomain), isNotFound, true},
		{"no storage vol is not-found", mk(golibvirt.ErrNoStorageVol), isNotFound, true},
		{"no storage pool is not-found", mk(golibvirt.ErrNoStoragePool), isNotFound, true},
		// Without this row the managed-network feature cannot work at all: an
		// absent network takes the error path instead of the create path, so
		// createNetwork is never reached. Nothing else in the suite notices,
		// because every other classification is still correct.
		{"no network is not-found", mk(golibvirt.ErrNoNetwork), isNotFound, true},
		{"invalid op is not not-found", mk(golibvirt.ErrOperationInvalid), isNotFound, false},
		{"plain error is not not-found", errors.New("boom"), isNotFound, false},

		{"vol exists is already-exists", mk(golibvirt.ErrStorageVolExist), isAlreadyExists, true},
		// NetworkCreate on an already-running network reports this, and the
		// caller treats it as success -- so it has to be recognised or a second
		// reconcile of a healthy network fails.
		{"network exists is already-exists", mk(golibvirt.ErrNetworkExist), isAlreadyExists, true},
		{"no domain is not already-exists", mk(golibvirt.ErrNoDomain), isAlreadyExists, false},

		{"invalid op is invalid-state", mk(golibvirt.ErrOperationInvalid), isInvalidState, true},
		{"no domain is not invalid-state", mk(golibvirt.ErrNoDomain), isInvalidState, false},
	} {
		if got := tc.check(tc.err); got != tc.want {
			t.Errorf("%s: got %v, want %v", tc.name, got, tc.want)
		}
	}
}

// A timeout recycles the connection to release the parked RPC. With no
// connection there is nothing to drop, and it must not panic -- otherwise the
// first timeout during startup would take the manager down instead of retrying.
func TestRecycleToleratesNoConnection(t *testing.T) {
	testProvider().recycle()

	var nilProvider *Provider
	nilProvider.recycle()
}

// forceClose exists because go-libvirt's Disconnect negotiates: it sends a close
// RPC and waits for the reply. In the only case that matters -- a daemon that
// has stopped replying -- that blocks exactly as hard as the call it was meant
// to rescue. Closing the socket underneath does not negotiate.
func TestTrackingDialerForceClosesTheConnection(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	defer func() { _ = ln.Close() }()
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			// Accept and never speak, which is the failure being modelled.
			defer func() { _ = c.Close() }()
		}
	}()

	d := newTrackingDialer(stubDialer{addr: ln.Addr().String()}, 5*time.Second)
	conn, err := d.Dial()
	if err != nil {
		t.Fatalf("dial: %v", err)
	}

	// A read would block indefinitely against this listener; forceClose must make
	// it return instead.
	readErr := make(chan error, 1)
	go func() {
		buf := make([]byte, 1)
		_, err := conn.Read(buf)
		readErr <- err
	}()

	d.forceClose()

	select {
	case <-readErr:
		// Released, which is the point.
	case <-time.After(5 * time.Second):
		t.Fatal("forceClose did not release a blocked read")
	}

	// Idempotent: teardown paths may call it more than once.
	d.forceClose()
}

func TestTrackingDialerForceCloseWithoutConnection(t *testing.T) {
	newTrackingDialer(stubDialer{addr: "127.0.0.1:1"}, time.Second).forceClose()
}

type stubDialer struct{ addr string }

func (s stubDialer) Dial() (net.Conn, error) { return net.Dial("tcp", s.addr) }

// parkedCall starts an RPC through call that stays parked, the way one does on
// a daemon that stopped answering, and returns a function that ends the
// context and waits for call to give up. The RPC is unparked only after call
// has returned: unparked on the context, it could answer first, and call would
// return its result without recycling.
func parkedCall(t *testing.T, p *Provider) (giveUp func()) {
	t.Helper()
	ctx, cancel := context.WithCancel(t.Context())
	started := make(chan struct{})
	done := make(chan struct{})
	unpark := make(chan struct{})
	t.Cleanup(func() { close(unpark) })
	go func() {
		defer close(done)
		_, _ = call(ctx, p, func(client) (struct{}, error) {
			close(started)
			<-unpark
			return struct{}{}, nil
		})
	}()
	<-started
	return func() {
		cancel()
		select {
		case <-done:
		case <-time.After(5 * time.Second):
			t.Fatal("call did not give up when its context ended")
		}
	}
}

// readReleased reports whether a read on conn returns within the wait, the way
// an RPC parked on it is released when it is dropped.
func readReleased(conn net.Conn, wait time.Duration) bool {
	_ = conn.SetReadDeadline(time.Now().Add(wait))
	_, err := conn.Read(make([]byte, 1))
	return err != nil && !errors.Is(err, os.ErrDeadlineExceeded)
}

// A timeout drops the socket its RPC was sent on, releasing the parked call --
// the reason call recycles at all.
func TestATimeoutDropsTheSocketItsRPCWasSentOn(t *testing.T) {
	d := newTrackingDialer(stubDialer{addr: silentListener(t)}, time.Second)
	conn, err := d.Dial()
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	p := installedOn(d)

	parkedCall(t, p)()

	if !readReleased(conn, 2*time.Second) {
		t.Fatal("the socket the timed-out RPC was sent on is still open")
	}
	if d.current() != nil {
		t.Fatal("the dropped socket is still the dialer's current one")
	}
}

// PET-68: the RPC's socket dropped and a reconnect registered another while it
// was parked. Its timeout must not close the replacement, which other callers
// are using; the socket it was sent on was already detached and closed by the
// reconnect.
func TestATimeoutDoesNotDropAReplacementSocket(t *testing.T) {
	d := newTrackingDialer(stubDialer{addr: silentListener(t)}, time.Second)
	first, err := d.Dial()
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	p := installedOn(d)

	giveUp := parkedCall(t, p)

	// The reconnect: the first socket is detached and closed, as
	// ensureConnected does, and a second registered.
	closeDetached(d.beginAttempt())
	second, err := d.Dial()
	if err != nil {
		t.Fatalf("redial: %v", err)
	}
	if second == first {
		t.Fatal("fixture: the redial returned the same socket")
	}

	giveUp()

	if d.current() != second {
		t.Fatal("the timeout detached the replacement socket")
	}
	if readReleased(second, 300*time.Millisecond) {
		t.Fatal("the timeout closed the replacement socket")
	}
	if !readReleased(first, 2*time.Second) {
		t.Fatal("fixture: the replaced socket was not closed by the reconnect")
	}
}

// While a reconnect runs, the dialer already holds the new attempt's socket but
// the installed client is still the old one, whose socket was detached. An RPC
// started in that window is sent through the old client, and its timeout must
// not drop the reconnect's socket mid-handshake: other callers are waiting on
// it, and a close landing at the end of the handshake is the PET-67 wedge.
func TestATimeoutDuringAReconnectDoesNotDropItsSocket(t *testing.T) {
	d := newTrackingDialer(stubDialer{addr: silentListener(t)}, time.Second)
	if _, err := d.Dial(); err != nil {
		t.Fatalf("dial: %v", err)
	}
	p := installedOn(d)

	// The reconnect has begun and dialled, but not yet installed its client.
	closeDetached(d.beginAttempt())
	handshaking, err := d.Dial()
	if err != nil {
		t.Fatalf("redial: %v", err)
	}

	parkedCall(t, p)()

	if d.current() != handshaking || readReleased(handshaking, 300*time.Millisecond) {
		t.Fatal("a timeout on the old client dropped the reconnect's socket")
	}
}

// installedOn is a Provider whose client is connected on d's current socket,
// as New and ensureConnected leave it.
func installedOn(d *trackingDialer) *Provider {
	return &Provider{dialer: d, lvConn: d.current()}
}

// The close a timeout triggers runs in the background: a TLS close can block
// for seconds on a peer that stopped reading, and the caller has already run
// out of time. Like TestGivingUpDoesNotWaitForTheSocketToClose, for recycle.
func TestATimeoutDoesNotWaitForTheSocketToClose(t *testing.T) {
	inner := &slowCloseDialer{addr: silentListener(t), release: make(chan struct{})}
	t.Cleanup(func() { close(inner.release) })
	d := newTrackingDialer(inner, time.Second)
	if _, err := d.Dial(); err != nil {
		t.Fatalf("dial: %v", err)
	}
	p := installedOn(d)

	giveUp := parkedCall(t, p)
	start := time.Now()
	giveUp()
	if waited := time.Since(start); waited > time.Second {
		t.Fatalf("the caller waited %s for its socket's Close", waited)
	}
	if !d.socketLost() {
		t.Fatal("the dropped socket was not marked dead before its close landed")
	}
}

// call2 drops only its own socket too.
func TestCall2DoesNotDropAReplacementSocket(t *testing.T) {
	d := newTrackingDialer(stubDialer{addr: silentListener(t)}, time.Second)
	if _, err := d.Dial(); err != nil {
		t.Fatalf("dial: %v", err)
	}
	p := installedOn(d)

	ctx, cancel := context.WithCancel(t.Context())
	started := make(chan struct{})
	done := make(chan struct{})
	unpark := make(chan struct{})
	t.Cleanup(func() { close(unpark) }) // see parkedCall
	go func() {
		defer close(done)
		_, _, _ = call2(ctx, p, func(client) (int, int, error) {
			close(started)
			<-unpark
			return 0, 0, nil
		})
	}()
	<-started
	closeDetached(d.beginAttempt())
	second, err := d.Dial()
	if err != nil {
		t.Fatalf("redial: %v", err)
	}
	cancel()
	<-done

	if d.current() != second || readReleased(second, 300*time.Millisecond) {
		t.Fatal("call2's timeout dropped the replacement socket")
	}
}

// A client whose socket was detached before it was installed -- an attempt
// abandoned just after its handshake -- has no socket to name. A timeout on it
// drops nothing, even when the next reconnect's socket is current by then.
func TestATimeoutWithNoRecordedSocketDropsNothing(t *testing.T) {
	d := newTrackingDialer(stubDialer{addr: silentListener(t)}, time.Second)
	p := installedOn(d) // nothing current: lvConn is nil
	handshaking, err := d.Dial()
	if err != nil {
		t.Fatalf("dial: %v", err)
	}

	parkedCall(t, p)()

	if d.current() != handshaking || readReleased(handshaking, 300*time.Millisecond) {
		t.Fatal("a timeout with no recorded socket dropped the current one")
	}
}

// Copilot on #63: the client the RPC is sent on and the socket its timeout
// drops are read together. A reconnect installed after call noted them does
// not move the RPC to the new client, where its timeout could not reach it.
func TestTheRPCIsSentOnTheClientNotedWithItsSocket(t *testing.T) {
	d := newTrackingDialer(stubDialer{addr: silentListener(t)}, time.Second)
	first, err := d.Dial()
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	p, noted := newFakeProvider(t)
	p.dialer, p.lvConn = d, d.current()
	_, other := newFakeProvider(t)

	ctx, cancel := context.WithCancel(t.Context())
	got := make(chan client, 1)
	unpark := make(chan struct{})
	t.Cleanup(func() { close(unpark) })
	done := make(chan struct{})
	go func() {
		defer close(done)
		_, _ = call(ctx, p, func(lv client) (struct{}, error) {
			// A reconnect lands before the RPC uses its client.
			p.lvMu.Lock()
			p.lv, p.lvConn = other, nil
			p.lvMu.Unlock()
			got <- lv
			<-unpark
			return struct{}{}, nil
		})
	}()
	if lv := <-got; lv != client(noted) {
		t.Fatal("the RPC was given a client other than the one noted with its socket")
	}
	cancel()
	<-done
	if !readReleased(first, 2*time.Second) {
		t.Fatal("the timeout did not drop the socket the RPC was sent on")
	}
}

// Copilot on #63: a socket detached by a timeout is closed in the background,
// and must not carry a write in the meantime -- the caller has given up and
// released its locks. Here its close never lands, so only the detach can stop
// the write.
func TestADetachedSocketRefusesWritesBeforeItsCloseLands(t *testing.T) {
	inner := &stuckCloseDialer{addr: silentListener(t), release: make(chan struct{})}
	t.Cleanup(func() { close(inner.release) })
	d := newTrackingDialer(inner, time.Second)
	conn, err := d.Dial()
	if err != nil {
		t.Fatalf("dial: %v", err)
	}

	// A write already in flight: the silent peer never reads, so a large one
	// blocks once the socket buffers fill.
	inFlight := make(chan error, 1)
	go func() {
		_, err := conn.Write(make([]byte, 64<<20))
		inFlight <- err
	}()
	time.Sleep(200 * time.Millisecond)

	d.release(conn)

	select {
	case err := <-inFlight:
		if err == nil {
			t.Fatal("the in-flight write completed on a detached socket")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("the in-flight write was not stopped when its socket was detached")
	}
	if _, err := conn.Write([]byte{1}); !errors.Is(err, net.ErrClosed) {
		t.Fatalf("write after detach = %v, want net.ErrClosed", err)
	}
}

// stuckCloseDialer hands out connections whose Close blocks until released,
// before closing anything: a close that has not landed yet.
type stuckCloseDialer struct {
	addr    string
	release chan struct{}
}

func (s *stuckCloseDialer) Dial() (net.Conn, error) {
	c, err := net.Dial("tcp", s.addr)
	if err != nil {
		return nil, err
	}
	return stuckCloseConn{c, s.release}, nil
}

type stuckCloseConn struct {
	net.Conn
	release chan struct{}
}

func (c stuckCloseConn) Close() error {
	<-c.release
	return c.Conn.Close()
}
