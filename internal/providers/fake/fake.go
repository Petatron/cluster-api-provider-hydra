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

// Package fake provides an in-memory MachineProvider for testing the
// reconciler without a hypervisor.
//
// This exists so reconciler behaviour -- idempotency, finalizers, condition
// transitions, what happens when a machine vanishes underneath us -- can be
// tested exhaustively and deterministically. Several of those cases are
// difficult to provoke against real libvirt and trivial to provoke here.
package fake

import (
	"context"
	"fmt"
	"sync"

	"github.com/Petatron/cluster-api-provider-hydra/internal/providers"
)

// Provider is an in-memory MachineProvider.
type Provider struct {
	mu       sync.Mutex
	machines map[string]*providers.MachineState // keyed by ID
	byName   map[string]string                  // name -> ID
	nextID   int

	// CreateCalls counts every Create, including idempotent repeats, so a test
	// can assert that a repeated reconcile did not create a second machine.
	CreateCalls int
	DeleteCalls int
	// DeleteByNamePools records the storagePool of every DeleteByName call.
	DeleteByNamePools []string

	// LastSpec is the spec of the most recent Create, recorded so a test can
	// assert what actually reached the backend. Bootstrap data in particular is
	// only observable here: it is deliberately absent from the API object, so
	// there is nowhere else to check that the controller passed it on.
	LastSpec providers.MachineSpec

	// LastInfrastructure is the spec of the most recent EnsureInfrastructure, so a
	// test can assert the cluster's pool and image actually reached the backend
	// rather than the manager's defaults.
	LastInfrastructure providers.InfrastructureSpec

	// InfrastructureChecks counts EnsureInfrastructure calls.
	InfrastructureChecks int

	// Injected failures. Set to make the corresponding call fail.
	CreateErr         error
	InfrastructureErr error
	GetErr            error
	FindErr           error
	DeleteErr         error
	ClaimErr          error

	// ClaimCalls counts ClaimOwner calls, including refused ones.
	ClaimCalls int

	// GuestStarts records the path of every StartInGuest call, in order.
	GuestStarts []string
	// GuestStatusCalls counts GuestStatus calls.
	GuestStatusCalls int
	// GuestStartErr and GuestStatusErr make the calls fail. GuestRunning
	// keeps GuestStatus answering "still running"; otherwise it answers
	// GuestResult.
	GuestStartErr  error
	GuestStatusErr error
	GuestRunning   bool
	GuestResult    providers.GuestRun
	// GuestPID, when non-zero, is the pid StartInGuest reports.
	GuestPID int

	// DefaultStoragePool is what StoragePoolFor answers for an empty request.
	DefaultStoragePool string

	// PoolsHoldingNone names the pools StoragePoolHoldsNone answers true for;
	// every other pool answers false, the cautious answer. HoldsNoneErr makes
	// the call fail, and HoldsNoneAsked records each pool it was asked about.
	PoolsHoldingNone map[string]bool
	HoldsNoneErr     error
	HoldsNoneAsked   []string

	// ReadyOnCreate controls whether machines report Ready immediately. Real
	// backends usually do not, so the default of false is the honest one.
	ReadyOnCreate bool

	// networks are managed networks by name, with the owner recorded on each
	// ("" for none). EnsureInfrastructure defines one when absent, with the
	// owner it was given, the way the libvirt backend does.
	networks map[string]string
	// NetworkUsers names networks a machine still references, so DeleteNetwork
	// refuses them.
	NetworkUsers map[string]bool
	// NetworkDeletes counts DeleteNetwork calls; DeletedNetworks names those
	// that removed something.
	NetworkDeletes   int
	DeletedNetworks  []string
	DeleteNetworkErr error

	// partials are names that have leftover resources but no machine -- a
	// volume created before DomainDefineXML failed. DeleteByName must remove
	// these; FindByName cannot see them.
	partials map[string]struct{}
}

// New returns an empty fake provider.
func New() *Provider {
	return &Provider{
		machines:     map[string]*providers.MachineState{},
		byName:       map[string]string{},
		partials:     map[string]struct{}{},
		networks:     map[string]string{},
		NetworkUsers: map[string]bool{},
	}
}

var _ providers.MachineProvider = (*Provider)(nil)

// Name implements providers.MachineProvider.
func (p *Provider) Name() string { return "fake" }

// StoragePoolFor implements providers.MachineProvider.
func (p *Provider) StoragePoolFor(requested string) string {
	if requested != "" {
		return requested
	}
	return p.DefaultStoragePool
}

// Create implements providers.MachineProvider, including its idempotency
// requirement on spec.Name.
func (p *Provider) Create(_ context.Context, spec providers.MachineSpec) (*providers.MachineState, error) {
	p.mu.Lock()
	defer p.mu.Unlock()

	p.CreateCalls++
	p.LastSpec = spec
	if p.CreateErr != nil {
		return nil, p.CreateErr
	}

	if id, ok := p.byName[spec.Name]; ok {
		return copyState(p.machines[id]), nil
	}

	p.nextID++
	id := fmt.Sprintf("fake-%d", p.nextID)
	state := &providers.MachineState{
		ID:    id,
		Name:  spec.Name,
		Owner: spec.OwnerUID,
		Ready: p.ReadyOnCreate,
		Addresses: []providers.Address{
			{Type: providers.AddressTypeHostname, Address: spec.Name},
		},
	}
	p.machines[id] = state
	p.byName[spec.Name] = id
	return copyState(state), nil
}

// EnsureInfrastructure implements providers.MachineProvider.
func (p *Provider) EnsureInfrastructure(_ context.Context, spec providers.InfrastructureSpec) error {
	p.mu.Lock()
	defer p.mu.Unlock()

	p.InfrastructureChecks++
	p.LastInfrastructure = spec
	if p.InfrastructureErr != nil {
		return p.InfrastructureErr
	}
	if n := spec.ManagedNetwork; n != nil {
		if _, ok := p.networks[n.Name]; !ok && n.Owner.ID != "" {
			p.networks[n.Name] = n.Owner.ID + "|" + n.Owner.Cluster
		} else if !ok {
			p.networks[n.Name] = ""
		}
	}
	return nil
}

// DeleteNetwork implements providers.MachineProvider.
func (p *Provider) DeleteNetwork(_ context.Context, name string, owner providers.NetworkOwner) error {
	p.mu.Lock()
	defer p.mu.Unlock()

	p.NetworkDeletes++
	if p.DeleteNetworkErr != nil {
		return p.DeleteNetworkErr
	}
	recorded, ok := p.networks[name]
	switch {
	case !ok:
		return nil
	case recorded == "" || recorded != owner.ID+"|"+owner.Cluster:
		return fmt.Errorf("%w: %s records owner %q", providers.ErrNetworkNotOwned, name, recorded)
	case p.NetworkUsers[name]:
		return fmt.Errorf("%w: %s", providers.ErrNetworkInUse, name)
	}
	delete(p.networks, name)
	p.DeletedNetworks = append(p.DeletedNetworks, name)
	return nil
}

// AddNetwork defines a network directly, standing in for one an operator made
// (owner "") or one made for another cluster: owner is "ID|namespace/name",
// as RecordedOwner builds it.
func (p *Provider) AddNetwork(name, owner string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.networks[name] = owner
}

// RecordedOwner renders an owner the way the fake records it.
func RecordedOwner(o providers.NetworkOwner) string { return o.ID + "|" + o.Cluster }

// HasNetwork reports whether a network is defined, and its recorded owner.
func (p *Provider) HasNetwork(name string) (string, bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	owner, ok := p.networks[name]
	return owner, ok
}

// Get implements providers.MachineProvider.
func (p *Provider) Get(_ context.Context, id string) (*providers.MachineState, error) {
	p.mu.Lock()
	defer p.mu.Unlock()

	if p.GetErr != nil {
		return nil, p.GetErr
	}
	state, ok := p.machines[id]
	if !ok {
		return nil, providers.ErrNotFound
	}
	return copyState(state), nil
}

// FindByName implements providers.MachineProvider.
func (p *Provider) FindByName(_ context.Context, name string) (*providers.MachineState, error) {
	p.mu.Lock()
	defer p.mu.Unlock()

	if p.FindErr != nil {
		return nil, p.FindErr
	}
	id, ok := p.byName[name]
	if !ok {
		return nil, providers.ErrNotFound
	}
	return copyState(p.machines[id]), nil
}

// Delete implements providers.MachineProvider. Deleting an absent machine
// succeeds, as the interface requires.
func (p *Provider) Delete(_ context.Context, id string) error {
	p.mu.Lock()
	defer p.mu.Unlock()

	p.DeleteCalls++
	if p.DeleteErr != nil {
		return p.DeleteErr
	}
	p.deleteLocked(id)
	return nil
}

// StoragePoolHoldsNone implements providers.MachineProvider.
func (p *Provider) StoragePoolHoldsNone(_ context.Context, pool, _ string) (bool, error) {
	p.mu.Lock()
	defer p.mu.Unlock()

	p.HoldsNoneAsked = append(p.HoldsNoneAsked, pool)
	if p.HoldsNoneErr != nil {
		return false, p.HoldsNoneErr
	}
	return p.PoolsHoldingNone[pool], nil
}

// DeleteByName implements providers.MachineProvider.
func (p *Provider) DeleteByName(_ context.Context, name, storagePool string) error {
	p.mu.Lock()
	defer p.mu.Unlock()

	p.DeleteCalls++
	p.DeleteByNamePools = append(p.DeleteByNamePools, storagePool)
	if p.DeleteErr != nil {
		return p.DeleteErr
	}
	delete(p.partials, name)
	if id, ok := p.byName[name]; ok {
		p.deleteLocked(id)
	}
	return nil
}

func (p *Provider) deleteLocked(id string) {
	state, ok := p.machines[id]
	if !ok {
		return
	}
	for name, mappedID := range p.byName {
		if mappedID == state.ID {
			delete(p.byName, name)
			break
		}
	}
	delete(p.machines, id)
}

// guestMachine answers ErrNotFound or ErrNotRunning the way a backend does.
// Callers hold p.mu.
func (p *Provider) guestMachine(id string) error {
	state, ok := p.machines[id]
	switch {
	case !ok:
		return providers.ErrNotFound
	case !state.Ready:
		return providers.ErrNotRunning
	}
	return nil
}

// StartInGuest implements providers.MachineProvider. The pid it returns is
// the number of starts so far.
func (p *Provider) StartInGuest(_ context.Context, id, path string) (int, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.GuestStarts = append(p.GuestStarts, path)
	if err := p.guestMachine(id); err != nil {
		return 0, err
	}
	if p.GuestStartErr != nil {
		return 0, p.GuestStartErr
	}
	if p.GuestPID != 0 {
		return p.GuestPID, nil
	}
	return len(p.GuestStarts), nil
}

// GuestStatus implements providers.MachineProvider.
func (p *Provider) GuestStatus(_ context.Context, id string, _ int) (*providers.GuestRun, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.GuestStatusCalls++
	if err := p.guestMachine(id); err != nil {
		return nil, err
	}
	if p.GuestStatusErr != nil {
		return nil, p.GuestStatusErr
	}
	if p.GuestRunning {
		return nil, nil
	}
	run := p.GuestResult
	return &run, nil
}

// ClaimOwner implements providers.MachineProvider: it compares and sets under
// one lock, which is the guarantee the interface asks a backend to approach.
func (p *Provider) ClaimOwner(_ context.Context, id, from, to string) error {
	p.mu.Lock()
	defer p.mu.Unlock()

	p.ClaimCalls++
	if p.ClaimErr != nil {
		return p.ClaimErr
	}
	state, ok := p.machines[id]
	if !ok {
		return providers.ErrNotFound
	}
	if state.Owner != from {
		return fmt.Errorf("%w: %s is owned by %q, not %q", providers.ErrOwnerMismatch, id, state.Owner, from)
	}
	state.Owner = to
	return nil
}

// SetOwner overwrites the recorded owner, standing in for a machine made
// before owners were recorded ("") or one another object owns.
func (p *Provider) SetOwner(id, owner string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if state, ok := p.machines[id]; ok {
		state.Owner = owner
	}
}

// AddPartial records leftover resources for a name that has no machine, so a
// test can assert DeleteByName still cleans them up.
func (p *Provider) AddPartial(name string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.partials[name] = struct{}{}
}

// PartialCount returns how many name-keyed leftovers currently exist.
func (p *Provider) PartialCount() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return len(p.partials)
}

// SetReady marks a machine ready, simulating a backend finishing provisioning
// between one reconcile and the next.
func (p *Provider) SetReady(id string, ready bool, addrs ...providers.Address) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if state, ok := p.machines[id]; ok {
		state.Ready = ready
		if len(addrs) > 0 {
			state.Addresses = addrs
		}
	}
}

// Count returns how many machines currently exist.
func (p *Provider) Count() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return len(p.machines)
}

// copyState defends against a caller mutating the fake's internal state, which
// would make tests pass for the wrong reason.
func copyState(s *providers.MachineState) *providers.MachineState {
	if s == nil {
		return nil
	}
	out := *s
	out.Addresses = append([]providers.Address(nil), s.Addresses...)
	return &out
}
