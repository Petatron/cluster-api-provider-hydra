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

package providers

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	dto "github.com/prometheus/client_model/go"

	"github.com/Petatron/cluster-api-provider-hydra/internal/metrics"
)

// The outcome label is the whole reason this decorator earns its place. A graph
// that cannot separate "the hypervisor refused" from "the hypervisor was not
// reachable" cannot tell a misconfigured cluster from a flaky one, which is the
// question an operator is actually asking.
func TestClassifyOutcome(t *testing.T) {
	for _, tc := range []struct {
		name string
		err  error
		want string
	}{
		{"nil", nil, outcomeSuccess},
		{"terminal", fmt.Errorf("%w: pool missing", ErrTerminal), outcomeTerminal},
		// Not a failure: Create's idempotency check and deletion both ask for
		// machines that may legitimately not exist. Counting those as errors
		// would make a healthy provider look broken.
		{"not found", fmt.Errorf("%w: no such machine", ErrNotFound), outcomeNotFound},
		{"unreachable", errors.New("dial unix: connection refused"), outcomeError},
		// Terminal wins when both are present: it is the actionable half.
		{"terminal wrapping not-found", fmt.Errorf("%w: %w", ErrTerminal, ErrNotFound), outcomeTerminal},
	} {
		if got := ClassifyOutcome(tc.err); got != tc.want {
			t.Errorf("ClassifyOutcome(%s) = %q, want %q", tc.name, got, tc.want)
		}
	}
}

// testHypervisor is the hypervisor label these tests record under.
const testHypervisor = "hypervisor.test:16514"

// A decorator that quietly changed behaviour would be worse than no metrics at
// all, so the pass-through is asserted rather than assumed.
func TestInstrumentedPassesResultsThrough(t *testing.T) {
	backend := &recordingProvider{state: &MachineState{ID: "abc"}}
	p := NewInstrumented(backend, testHypervisor)

	state, err := p.Create(t.Context(), MachineSpec{Name: "worker-1"})
	if err != nil || state == nil || state.ID != "abc" {
		t.Fatalf("Create() = %v, %v; want the backend's own result", state, err)
	}
	if backend.lastSpec.Name != "worker-1" {
		t.Errorf("spec reached the backend as %q, want worker-1", backend.lastSpec.Name)
	}

	wantErr := errors.New("boom")
	backend.err = wantErr
	if _, err := p.Get(t.Context(), "abc"); !errors.Is(err, wantErr) {
		t.Errorf("Get() = %v, want the backend's error unchanged", err)
	}
}

// The dial is the operation most likely to hang -- an unreachable hypervisor
// consumes the whole timeout -- and it happens inside the constructor, before
// there is a provider to wrap. Without this it would be the only operation
// producing no sample at all, which is exactly the case the metric exists for.
//
// The histogram is a package-level collector, so earlier runs in the same
// process (-count=N) have already left samples and series behind. Everything
// is therefore asserted as a delta, never as an absolute.
func TestObserveDialRecordsASample(t *testing.T) {
	// Labelled as a failed reach, not as a refusal: an unreachable hypervisor is
	// the thing an operator waits out, not the thing they go and fix.
	obs, err := metrics.ProviderOperationDuration.GetMetricWithLabelValues("Dial", outcomeError, testHypervisor)
	if err != nil {
		t.Fatalf("no Dial/%s series: %v", outcomeError, err)
	}
	dialBefore := sampleCount(t, obs.(prometheus.Metric))
	totalBefore := totalSampleCount(t, metrics.ProviderOperationDuration)

	ObserveDial(testHypervisor, time.Now(), errors.New("dial unix: connection refused"))

	if after := sampleCount(t, obs.(prometheus.Metric)); after != dialBefore+1 {
		t.Errorf("Dial/%s samples %d -> %d, want one more", outcomeError, dialBefore, after)
	}
	// Exactly one sample anywhere: not also recorded under a second label set.
	if after := totalSampleCount(t, metrics.ProviderOperationDuration); after != totalBefore+1 {
		t.Errorf("samples across all series %d -> %d, want one more", totalBefore, after)
	}
}

// Every method is timed under its own name. A method that fell through to the
// embedded provider untimed would still compile and still work -- and leave a
// gap in the dashboard exactly where nobody would think to look.
func TestInstrumentedTimesEveryOperation(t *testing.T) {
	backend := &recordingProvider{err: fmt.Errorf("%w: gone", ErrNotFound)}
	p := NewInstrumented(backend, testHypervisor)

	ops := map[string]func() error{
		"Create":     func() error { _, err := p.Create(t.Context(), MachineSpec{}); return err },
		"Get":        func() error { _, err := p.Get(t.Context(), "abc"); return err },
		"FindByName": func() error { _, err := p.FindByName(t.Context(), "worker-1"); return err },
		"Delete":     func() error { return p.Delete(t.Context(), "abc") },
		"DeleteByName": func() error {
			return p.DeleteByName(t.Context(), "worker-1", "")
		},
		"StoragePoolHoldsNone": func() error {
			_, err := p.StoragePoolHoldsNone(t.Context(), "pool", "worker-1")
			return err
		},
		"EnsureInfrastructure": func() error {
			return p.EnsureInfrastructure(t.Context(), InfrastructureSpec{})
		},
		"ClaimOwner":    func() error { return p.ClaimOwner(t.Context(), "abc", "", "uid") },
		"DeleteNetwork": func() error { return p.DeleteNetwork(t.Context(), "net", NetworkOwner{}) },
		"StartInGuest":  func() error { _, err := p.StartInGuest(t.Context(), "id", "/x"); return err },
		"GuestStatus":   func() error { _, err := p.GuestStatus(t.Context(), "id", 1); return err },
	}
	// Name is a constant and StoragePoolFor reads configuration; neither is a
	// backend operation, and neither touches the hypervisor.
	local := map[string]bool{"Name": true, "StoragePoolFor": true}
	for m := range reflect.TypeFor[MachineProvider]().Methods() {
		if !local[m.Name] && ops[m.Name] == nil {
			t.Errorf("MachineProvider.%s is not checked here", m.Name)
		}
	}

	for op, run := range ops {
		t.Run(op, func(t *testing.T) {
			obs, err := metrics.ProviderOperationDuration.GetMetricWithLabelValues(op, outcomeNotFound, testHypervisor)
			if err != nil {
				t.Fatalf("no %s/%s series: %v", op, outcomeNotFound, err)
			}
			before := sampleCount(t, obs.(prometheus.Metric))

			if err := run(); !errors.Is(err, ErrNotFound) {
				t.Fatalf("%s() = %v, want the backend's error unchanged", op, err)
			}
			if backend.lastOp != op {
				t.Errorf("backend saw %q, want %q", backend.lastOp, op)
			}
			if after := sampleCount(t, obs.(prometheus.Metric)); after != before+1 {
				t.Errorf("%s/%s samples %d -> %d, want one more", op, outcomeNotFound, before, after)
			}
		})
	}
}

func sampleCount(t *testing.T, m prometheus.Metric) uint64 {
	t.Helper()
	var out dto.Metric
	if err := m.Write(&out); err != nil {
		t.Fatalf("reading the histogram: %v", err)
	}
	return out.GetHistogram().GetSampleCount()
}

func totalSampleCount(t *testing.T, c prometheus.Collector) uint64 {
	t.Helper()
	ch := make(chan prometheus.Metric)
	go func() { c.Collect(ch); close(ch) }()
	var total uint64
	for m := range ch {
		total += sampleCount(t, m)
	}
	return total
}

func TestNewInstrumentedTolerantOfNil(t *testing.T) {
	// The factory in main can fail before a provider exists; wrapping nil must
	// not turn that into a nil-pointer dereference two layers away.
	if got := NewInstrumented(nil, testHypervisor); got != nil {
		t.Errorf("NewInstrumented(nil) = %v, want nil", got)
	}
}

type recordingProvider struct {
	state    *MachineState
	err      error
	lastSpec MachineSpec
	lastOp   string
}

func (p *recordingProvider) Name() string { return "recording" }

func (p *recordingProvider) StoragePoolFor(requested string) string { return requested }

func (p *recordingProvider) Create(_ context.Context, spec MachineSpec) (*MachineState, error) {
	p.lastOp, p.lastSpec = "Create", spec
	return p.state, p.err
}

func (p *recordingProvider) Get(_ context.Context, _ string) (*MachineState, error) {
	p.lastOp = "Get"
	return p.state, p.err
}

func (p *recordingProvider) FindByName(_ context.Context, _ string) (*MachineState, error) {
	p.lastOp = "FindByName"
	return p.state, p.err
}

func (p *recordingProvider) Delete(_ context.Context, _ string) error {
	p.lastOp = "Delete"
	return p.err
}

func (p *recordingProvider) StoragePoolHoldsNone(_ context.Context, _, _ string) (bool, error) {
	p.lastOp = "StoragePoolHoldsNone"
	return false, p.err
}

func (p *recordingProvider) DeleteByName(_ context.Context, _, _ string) error {
	p.lastOp = "DeleteByName"
	return p.err
}

func (p *recordingProvider) EnsureInfrastructure(_ context.Context, _ InfrastructureSpec) error {
	p.lastOp = "EnsureInfrastructure"
	return p.err
}

func (p *recordingProvider) ClaimOwner(_ context.Context, _, _, _ string) error {
	p.lastOp = "ClaimOwner"
	return p.err
}

func (p *recordingProvider) DeleteNetwork(_ context.Context, _ string, _ NetworkOwner) error {
	p.lastOp = "DeleteNetwork"
	return p.err
}

func (p *recordingProvider) StartInGuest(_ context.Context, _, _ string) (int, error) {
	p.lastOp = "StartInGuest"
	return 1, p.err
}

func (p *recordingProvider) GuestStatus(_ context.Context, _ string, _ int) (*GuestRun, error) {
	p.lastOp = "GuestStatus"
	return nil, p.err
}

// Every sample carries the hypervisor its provider was wrapped with, so two
// providers in one manager never share a series (PET-38).
func TestInstrumentedLabelsItsHypervisor(t *testing.T) {
	a := NewInstrumented(&recordingProvider{}, "a.test:16514")
	b := NewInstrumented(&recordingProvider{}, "b.test:16514")
	series := func(h string) prometheus.Metric {
		obs, err := metrics.ProviderOperationDuration.GetMetricWithLabelValues("Get", outcomeSuccess, h)
		if err != nil {
			t.Fatalf("no Get/%s/%s series: %v", outcomeSuccess, h, err)
		}
		return obs.(prometheus.Metric)
	}
	beforeA, beforeB := sampleCount(t, series("a.test:16514")), sampleCount(t, series("b.test:16514"))

	_, _ = a.Get(t.Context(), "abc")
	_, _ = a.Get(t.Context(), "abc")
	_, _ = b.Get(t.Context(), "abc")

	if got := sampleCount(t, series("a.test:16514")) - beforeA; got != 2 {
		t.Errorf("a.test samples +%d, want +2", got)
	}
	if got := sampleCount(t, series("b.test:16514")) - beforeB; got != 1 {
		t.Errorf("b.test samples +%d, want +1", got)
	}
}
