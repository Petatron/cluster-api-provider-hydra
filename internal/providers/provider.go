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

// Package providers defines the boundary between Hydra's Cluster API-facing
// controllers and the infrastructure backends that actually create machines.
//
// The controller owns everything Cluster API cares about: contracts, conditions,
// status, finalizers, owner references, providerID publication. A backend owns
// exactly one thing -- turning a MachineSpec into a running machine, and back.
//
// Nothing in this package may reference a specific backend. If a type here needs
// to know it is talking to libvirt, the boundary is in the wrong place.
package providers

import (
	"context"
	"errors"
	"fmt"
)

// ErrNotFound is returned by Get and FindByName when the machine does not exist.
//
// Delete never returns it: deleting an absent machine is the desired end state
// during teardown, so it reports success. A provider that returned ErrNotFound
// from Delete would wedge finalizers forever.
var ErrNotFound = errors.New("machine not found")

// ErrInvalidID marks a machine ID the backend can never resolve, as opposed to
// one that merely does not exist right now.
//
// providerID is writable at creation, so a value can be syntactically valid to
// the controller and still be meaningless to the backend. Without a distinct
// signal, deletion would treat that as a real failure and wedge the finalizer
// permanently -- even though the backend name can still identify and clean up
// the machine's resources.
var ErrInvalidID = errors.New("machine id is not valid for this backend")

// ErrTerminal marks a failure the provider cannot recover from by retrying.
//
// Backends wrap it around configuration-shaped errors -- a missing image, a
// nonexistent storage pool -- as distinct from an unreachable hypervisor, which
// is expected to succeed on a later attempt.
//
// The distinction has teeth: the controller only raises its terminal
// ProvisioningFailed condition for these, and a MachineHealthCheck or an
// operator may act on that condition. Reporting a transient network blip as
// terminal would invite remediation of a machine that was about to be fine.
var ErrTerminal = errors.New("terminal provider failure")

// ErrOwnerMismatch is ClaimOwner finding a different owner recorded than the
// one the caller expected: another object, or another management cluster, has
// the machine. It is terminal, because no retry changes who owns a machine.
var ErrOwnerMismatch = fmt.Errorf("%w: machine is owned by another object", ErrTerminal)

// ErrNetworkNotOwned is DeleteNetwork finding a network it may not remove: one
// with no owner record, which Hydra adopted or which predates owner records,
// or one recorded as another cluster's. Not a failure -- leaving such a
// network alone is the point -- so it is neither terminal nor retried.
var ErrNetworkNotOwned = errors.New("network was not created for this cluster")

// ErrNetworkInUse is DeleteNetwork finding a machine still attached to the
// network. Retry: it clears once that machine is gone.
var ErrNetworkInUse = errors.New("network is still in use")

// AddressType classifies a machine address, mirroring the Cluster API
// MachineAddress types the controller surfaces on status.
type AddressType string

const (
	AddressTypeHostname   AddressType = "Hostname"
	AddressTypeInternalIP AddressType = "InternalIP"
	AddressTypeExternalIP AddressType = "ExternalIP"
)

// Address is one address assigned to a machine.
type Address struct {
	Type    AddressType
	Address string
}

// Image identifies the base image a machine boots from. Resolution is the
// backend's problem: Name refers to something the backend already holds, and
// URL is a fallback source for backends that can fetch.
type Image struct {
	Name     string
	URL      string
	Checksum string
}

// Network is one network attachment. Name is backend-defined and passed through
// uninterpreted -- a libvirt bridge, a Proxmox vmbr, whatever the backend means.
type Network struct {
	Name string
}

// ManagedNetwork is a network the provider creates and owns, rather than one an
// operator prepared and the provider merely attaches to.
//
// It exists so a cluster's control-plane endpoint can come from a range the
// provider controls. On a network someone else runs there is no way to know
// which addresses its DHCP server may hand out -- the ones it has already
// issued say nothing about the bounds of its pool -- and the endpoint is
// immutable, so guessing wrong is not repairable. Setting the range makes every
// address outside it free by construction.
//
// A backend with no notion of this may reject it; none is required to invent one.
type ManagedNetwork struct {
	Name string

	// Subnet in CIDR form. The first address is the gateway.
	Subnet string

	// DHCPStart and DHCPEnd bound what machines may be given. What they leave
	// out is the point: that is the space the endpoint comes from.
	DHCPStart string
	DHCPEnd   string

	// Owner is recorded on a network the backend creates, and only then: it is
	// what lets DeleteNetwork tell a network made for this cluster from one it
	// adopted (PET-41). Zero means record none.
	Owner NetworkOwner
}

// NetworkOwner identifies the cluster a managed network was created for.
type NetworkOwner struct {
	// ID is the cluster's network-owner ID: random, recorded on the HydraCluster
	// once, and carried across a move.
	ID string
	// Cluster is the cluster's namespace/name.
	//
	// Both are recorded, and a backend must compare both before removing a
	// network: the ID lives in an annotation and can be copied, and requiring
	// the namespace/name too means a copied ID is honoured only by an object
	// of the same name -- which is what a moved cluster is.
	Cluster string
}

// NodePlatform is the platform of the Kubernetes node a machine becomes, as
// opposed to the platform of the machine itself.
//
// It exists for scale-from-zero. Cluster Autoscaler simulates a node for a pool
// that has no replicas, and needs its architecture and operating system to build
// the kubernetes.io/arch and kubernetes.io/os labels that pod scheduling is
// predicated on. There is no Node to read them from, and no user field that
// could be trusted to state them: a machine boots what the backend can build, so
// only the backend knows.
//
// Deliberately NOT a method on MachineProvider. It is a property of the backend
// implementation, not of a connection to one, and the values can never change
// for a given build. Requiring a live provider to report them would make
// scale-from-zero depend on the hypervisor being reachable, so a routine blip
// would stop an autoscaler from sizing a pool -- for an answer that was already
// fixed at compile time.
type NodePlatform struct {
	// Architecture is the Kubernetes CPU architecture, e.g. "amd64". This is the
	// Kubernetes spelling, not the backend's: libvirt calls the same thing
	// "x86_64", and the value that reaches a node label has to be the former.
	Architecture string

	// OperatingSystem is the Kubernetes operating system, e.g. "linux".
	OperatingSystem string
}

// InfrastructureSpec describes the cluster-scoped prerequisites a backend needs
// in place before any machine can be created.
//
// It exists so those can be checked once, at cluster level, instead of being
// discovered separately by every machine. A missing storage pool fails every
// machine in the cluster identically; reporting it once on the cluster is both
// cheaper and far easier to act on.
type InfrastructureSpec struct {
	// StoragePool is where machine disks will be created. Empty means the
	// backend's own default.
	StoragePool string

	// Image is the base image machines will be cloned from. A zero value means
	// the backend's own default.
	Image Image

	// ManagedNetwork, when set, is created if absent and verified if present --
	// the same shape as the checks above it, and for the same reason: an absence
	// that would fail every machine identically belongs on the cluster, reported
	// once.
	ManagedNetwork *ManagedNetwork
}

// MachineSpec is the backend-neutral description of a machine to create.
//
// Sizes are in bytes rather than Kubernetes quantities: quantities belong to the
// API surface, and converting once at the boundary keeps unit handling out of
// every backend.
type MachineSpec struct {
	// Name is the machine's identity on the backend, and backends must treat it
	// as the idempotency key -- see MachineProvider.Create.
	//
	// It must be GLOBALLY UNIQUE on the backend, not merely unique within a
	// Kubernetes namespace. A libvirt domain name is flat: two HydraMachines
	// called "worker-1" in different namespaces would otherwise adopt, and then
	// delete, each other's VM. The controller therefore derives this from
	// namespace, name and object UID rather than from the object name alone.
	Name string

	// OwnerUID is recorded on the backend at creation as the machine's owner:
	// the UID of the object that asked for it. See MachineState.Owner.
	OwnerUID string

	VCPUs       int32
	MemoryBytes int64
	DiskBytes   int64

	Image    Image
	Networks []Network

	// ManagedNetwork, when set, gets an interface on this machine IN ADDITION to
	// Networks, not instead of them. The site network is what gives a machine
	// internet access and the address it registers with; this one carries the
	// cluster's endpoint. A machine attached only to the managed network could
	// not install anything at boot.
	ManagedNetwork *ManagedNetwork

	// StoragePool is where this machine's disks are created, and where its base
	// image is expected to be found. Empty means the backend's own default.
	//
	// Cluster-scoped in the API above this: every machine in a cluster shares one
	// pool, because the base image has to live somewhere both the pool and the
	// clone agree on.
	StoragePool string

	// Hostname is the name the machine should call itself, and through it the
	// name it registers in Kubernetes under.
	//
	// It is separate from Name because the two answer different questions. Name
	// must be globally unique on the backend and is derived from a hash, which
	// makes it unsuitable as a node name; Hostname is the human-facing identity
	// and comes from the Cluster API Machine.
	//
	// A backend that cannot set a hostname may ignore this, but should expect
	// every machine cloned from one base image to answer to the same name.
	Hostname string

	// BootstrapData is cloud-init user-data, attached to the machine so it can
	// configure itself on first boot.
	//
	// Empty is a supported state, not a missing value: a machine created with no
	// bootstrap data boots but never joins a cluster, which is how the
	// infrastructure half is exercised without Cluster API in the picture.
	//
	// Backends that cannot deliver it MUST fail rather than ignore it. Silently
	// dropping it produces a machine that comes up, looks healthy to the backend,
	// and never joins anything -- a failure that only surfaces much later, as a
	// Machine that never gets a Node.
	BootstrapData []byte
}

// MachineState is what a backend reports back about a machine.
type MachineState struct {
	// ID is the backend-native identifier, e.g. a libvirt domain UUID.
	ID string

	// Name is the machine's name on the backend, echoed back so the caller can
	// confirm it found what it expected.
	//
	// This exists for a specific attack: providerID is a user-writable spec field
	// at creation time, so anyone able to create a HydraMachine can point it at an
	// unrelated machine's ID. Format and backend validation do not catch that --
	// only comparing the resolved machine's name against the one this object owns
	// does. Never run a destructive operation without that comparison.
	Name string

	// Owner is the UID recorded on the backend as the machine's owner, or empty
	// for a machine made before owners were recorded.
	//
	// The name alone cannot settle ownership once an object can move between
	// management clusters (PET-76). A moved object has to derive the same name
	// from carried-over metadata, and a copy of that metadata on a second cluster
	// derives it just as well. Only a record on the backend, which a moved object
	// takes over exactly once with ClaimOwner, tells the copy that is current
	// from the copy that is stale.
	Owner string

	// Ready reports that the machine is running and, as far as the backend can
	// tell, usable. It does not mean the machine has joined a cluster -- that is
	// Kubernetes' judgement, not the backend's.
	Ready bool

	Addresses []Address
}

// MachineProvider is implemented by each infrastructure backend.
//
// Every method takes a context because the backend may be remote. Per
// architectural principle 9, Hydra must not assume the controller and the
// hypervisor share a host: they may be a WAN hop apart, in another building.
// Implementations must therefore honour cancellation, and must be safe to retry
// after a failure that may or may not have taken effect.
type MachineProvider interface {
	// Name identifies the backend, and becomes the middle segment of the
	// providerID: hydra://<name>/<id>.
	Name() string

	// StoragePoolFor returns the pool Create would build in when given
	// MachineSpec.StoragePool = requested: requested itself, or the backend's
	// default when it is empty. Empty when the backend has no default either.
	//
	// The caller records it before Create, so teardown knows where the volumes
	// went even after the object that named the pool, or the default, has gone.
	StoragePoolFor(requested string) string

	// Create makes a machine, and MUST be idempotent on spec.Name.
	//
	// This is not a nicety. A reconcile can be interrupted between creating a
	// machine and persisting its providerID, and the next reconcile will call
	// Create again with the same spec. If Create were not idempotent, that window
	// would produce a second machine that nothing owns and nothing cleans up --
	// which is precisely the "exactly one VM per HydraMachine" guarantee failing
	// in the least visible way possible.
	//
	// Implementations must therefore look for an existing machine by name first,
	// and return it rather than creating another.
	//
	// Adoption must depend on nothing but spec.Name. A caller recovering from
	// that crash window may be unable to supply the rest -- bootstrap data in
	// particular is fetched from a Secret that can be rotated or cleaned up once
	// the machine is running -- so an implementation that consulted other fields
	// while adopting would make the machine unrecoverable.
	Create(ctx context.Context, spec MachineSpec) (*MachineState, error)

	// Get returns the machine's current state, or ErrNotFound.
	Get(ctx context.Context, id string) (*MachineState, error)

	// FindByName resolves the idempotency key back to a machine, or ErrNotFound.
	//
	// This exists for one specific crash window: Create can succeed and the
	// providerID patch that records its ID can then fail. Deletion would
	// otherwise find no ID, skip backend cleanup, release the finalizer, and
	// orphan a running machine permanently. Given only the name, the controller
	// can still find and remove it.
	FindByName(ctx context.Context, name string) (*MachineState, error)

	// Delete removes the machine and everything the backend created for it.
	//
	// Deleting a machine that does not exist MUST succeed. Teardown is retried,
	// and the second attempt finding nothing is success, not failure.
	Delete(ctx context.Context, id string) error

	// EnsureInfrastructure makes the cluster-scoped prerequisites in spec usable,
	// and reports whether machines could now be created against them.
	//
	// Wraps ErrTerminal when they are absent or misconfigured, and an unwrapped
	// error when the backend simply could not be reached -- the same distinction
	// Create draws, and for the same reason: only the first should invite
	// intervention.
	//
	// The line this draws is ownership, not action. An implementation MAY create
	// what the cluster explicitly asked it to own -- ManagedNetwork is the only
	// such field today -- and MUST NOT create, reconfigure or remove anything
	// else. A storage pool and a base image are the operator's; finding them
	// absent is reported, never fixed.
	//
	// It was called CheckInfrastructure, and said implementations must create
	// nothing. That was true until a cluster could declare a network it wanted
	// Hydra to own, and a name promising a pure check while the libvirt backend
	// defined networks was worse than either behaviour.
	EnsureInfrastructure(ctx context.Context, spec InfrastructureSpec) error

	// DeleteByName removes the machine and any partial resources keyed by the
	// idempotency name -- including a clone volume whose domain was never
	// defined. Create can crash after allocating the volume and before defining
	// the domain; FindByName would then report not-found and deletion would
	// release the finalizer, permanently leaving the qcow2 behind.
	//
	// storagePool is the effective pool the machine's volumes were created in:
	// what StoragePoolFor resolved, a backend default included, as recorded when
	// the machine was first created -- not the value requested, and not whatever
	// the default is now. When nothing was recorded -- a machine created before
	// the record existed, or adopted rather than created -- the caller passes its
	// best re-resolution (the cluster's current pool), which may be empty; a
	// backend then falls back to resolving it as Create would. A leftover can
	// only be in that pool, so that is the one place deletion must not report
	// success while it cannot be searched. Elsewhere a backend may skip what it
	// cannot see: holding every deletion on an unrelated, unsearchable store
	// would stall scale-down and cluster deletion over a leftover that could not
	// exist there.
	//
	// As with Delete, removing nothing succeeds -- with that one exception: when
	// the machine's own pool cannot be searched, nothing found is not proof, and
	// deletion fails until it can be.
	DeleteByName(ctx context.Context, name, storagePool string) error

	// StoragePoolHoldsNone reports whether the storage pool named pool provably
	// holds none of the volumes Create makes for the machine name: the pool is
	// not defined, or it can be searched and holds neither. Anything short of
	// proof -- a pool that cannot be searched now -- is false. An error is a
	// failure to ask, and says nothing either way.
	//
	// The controller asks before it gives up a recorded pool that the cluster no
	// longer resolves (see infrav1.StoragePoolAnnotation): the record is only
	// safe to replace when nothing of the machine's can be in that pool.
	StoragePoolHoldsNone(ctx context.Context, pool, name string) (bool, error)

	// ClaimOwner records the UID in `to` as the machine's owner if, and only if,
	// the UID in `from` is the owner recorded now -- an empty `from` meaning none
	// is recorded. Otherwise it changes nothing and returns ErrOwnerMismatch. It
	// returns ErrNotFound when the machine does not exist.
	//
	// The comparison is the point: it is what lets exactly one of two copies of
	// a moved object take a machine over. A backend that cannot compare and set
	// atomically must still compare first; its window is then the time between
	// the two, which is documented where it applies.
	ClaimOwner(ctx context.Context, id, from, to string) error

	// DeleteNetwork removes the managed network called name if it was created
	// for owner and nothing uses it. It returns nil once the network is gone,
	// including when it was never there; ErrNetworkNotOwned when the network
	// records no owner or another one, which it leaves alone; and
	// ErrNetworkInUse while any machine on the host still references it.
	DeleteNetwork(ctx context.Context, name string, owner NetworkOwner) error

	// StartInGuest starts the program at path inside the machine's guest,
	// without arguments, and returns its process ID there. It returns
	// ErrNotFound when the machine does not exist and ErrNotRunning when it is
	// not running.
	StartInGuest(ctx context.Context, id, path string) (int, error)

	// GuestStatus reports how the program StartInGuest started as pid ended,
	// or nil while it is still running. ErrNotFound and ErrNotRunning as for
	// StartInGuest; a program that exits non-zero is a result, not an error.
	GuestStatus(ctx context.Context, id string, pid int) (*GuestRun, error)
}

// ErrNotRunning is returned by StartInGuest and GuestStatus when the machine
// is not running.
var ErrNotRunning = errors.New("machine is not running")

// ErrGuestOutcomeUnknown is returned by StartInGuest when the request may
// have reached the guest but no answer came back (a timeout, a dropped
// connection): the program may or may not be running.
var ErrGuestOutcomeUnknown = errors.New("the guest's answer was lost")

// ErrGuestRefused is returned by StartInGuest and GuestStatus when the guest
// itself refused the request -- the program does not exist or cannot be run,
// or the guest does not know the process (it was restarted, or its exit was
// already reported). Retrying cannot change the answer.
var ErrGuestRefused = errors.New("the guest refused the request")

// GuestRun is how a program started by StartInGuest ended.
type GuestRun struct {
	// ExitCode is the program's exit status; 128+N for a program killed by
	// signal N.
	ExitCode int
	// Output is the program's standard output then standard error, as the
	// guest reported them (the guest agent truncates long output).
	Output string
}

// ProviderID renders the Cluster API providerID for a machine.
//
// The Kubernetes Node reports the same string, which is how Cluster API pairs a
// Machine with its Node. Its shape is therefore load-bearing and must stay
// stable across releases.
func ProviderID(backend, id string) string {
	return fmt.Sprintf("hydra://%s/%s", backend, id)
}

// ParseProviderID extracts the backend name and machine ID from a providerID.
func ParseProviderID(providerID string) (backend, id string, err error) {
	const prefix = "hydra://"
	if len(providerID) <= len(prefix) || providerID[:len(prefix)] != prefix {
		return "", "", fmt.Errorf("providerID %q is not a Hydra provider ID", providerID)
	}
	rest := providerID[len(prefix):]
	for i := 0; i < len(rest); i++ {
		if rest[i] == '/' {
			if i == 0 || i == len(rest)-1 {
				break
			}
			return rest[:i], rest[i+1:], nil
		}
	}
	return "", "", fmt.Errorf("providerID %q is malformed, want hydra://<backend>/<id>", providerID)
}
