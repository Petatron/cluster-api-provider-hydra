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
	"encoding/xml"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	golibvirt "github.com/digitalocean/go-libvirt"

	"github.com/Petatron/cluster-api-provider-hydra/internal/providers"
)

const operatorVolume = "postgres-data.qcow2"

// seedMachine puts testSpec's machine, running, in pool as Create would have
// left it -- root disk, cloud-init image and domain -- plus any extra disk
// paths attached to the domain by hand.
func seedMachine(t *testing.T, f *fakeLibvirt, pool string, extraDisks ...string) *fakeDomain {
	t.Helper()
	spec := testSpec()
	fp := f.pools[pool]
	fp.vols[rootVolumeName(spec.Name)] = &fakeVol{}
	fp.vols[cidataVolumeName(spec.Name)] = &fakeVol{}

	def := parseDomain(t, domainXML(spec, fp.dir+"/"+rootVolumeName(spec.Name), fp.dir+"/"+cidataVolumeName(spec.Name)))
	for _, p := range extraDisks {
		def.Devices.Disks = append(def.Devices.Disks, diskDef{Type: diskTypeFile, Source: diskSourceDef{File: p}})
	}
	// A network-backed disk has no file source, and is nothing to reclaim.
	def.Devices.Disks = append(def.Devices.Disks, diskDef{Type: "network"})
	out, err := xml.Marshal(def)
	if err != nil {
		t.Fatal(err)
	}
	// Live XML nests the clone's backing chain inside its disk. The base image
	// appears there as a <source> too, one level down.
	backing := `<backingStore type="file"><source file="` + f.pools[testPool].dir + "/" + testImage +
		`"></source></backingStore><target dev="vda"`
	desc := strings.Replace(string(out), `<target dev="vda"`, backing, 1)
	if desc == string(out) {
		t.Fatal("no root disk to attach a backing store to")
	}
	return f.addDomain(spec.Name, desc, true)
}

// listPools is the RPC teardown lists every pool with, running and stopped in
// one answer.
const listPools = "ConnectListAllStoragePools"

// lookupVolByName is the RPC teardown asks a pool with: its answer alone says
// whether a volume is there, gone, or unknowable because the pool is stopped.
const lookupVolByName = "StorageVolLookupByName"

// readPoolXML is how teardown learns a pool's directory, running or not.
const readPoolXML = "StoragePoolGetXMLDesc"

// otherPool is a pool that is not the machine's own.
const otherPool = "other"

// poolStops names the subtest where a pool stops mid-sweep.
const poolStops = "stops"

// StoragePoolFor must answer as Create resolves the pool, or the recorded pool
// would send teardown somewhere Create never built.
func TestStoragePoolForResolvesAsCreateDoes(t *testing.T) {
	p, _ := newFakeProvider(t)
	if got := p.StoragePoolFor("named-pool"); got != "named-pool" {
		t.Errorf("StoragePoolFor(named-pool) = %q", got)
	}
	if got := p.StoragePoolFor(""); got != testPool {
		t.Errorf("StoragePoolFor(\"\") = %q, want the configured %q", got, testPool)
	}
	p.cfg.StoragePool = ""
	if got := p.StoragePoolFor(""); got != "" {
		t.Errorf("StoragePoolFor(\"\") with no default = %q, want empty", got)
	}
}

// machineGone reports whether the machine seedMachine builds is fully reclaimed.
func machineGone(f *fakeLibvirt, pool string) bool {
	name := testSpec().Name
	_, defined := f.domains[name]
	return !defined && !f.hasVol(pool, rootVolumeName(name)) && !f.hasVol(pool, cidataVolumeName(name))
}

// Both volumes Hydra made go; a volume the operator attached and the shared
// base image stay. Either mistake loses data.
func TestDeleteReclaimsExactlyWhatCreateMade(t *testing.T) {
	p, f := newFakeProvider(t)
	f.pools[testPool].vols[operatorVolume] = &fakeVol{}
	d := seedMachine(t, f, testPool, f.pools[testPool].dir+"/"+operatorVolume)

	if err := p.Delete(t.Context(), formatUUID(d.dom.UUID)); err != nil {
		t.Fatalf("Delete: %v", err)
	}
	if !machineGone(f, testPool) {
		t.Error("the machine's domain or volumes survived")
	}
	if !f.hasVol(testPool, operatorVolume) {
		t.Error("a volume the operator attached by hand was destroyed")
	}
	if !f.hasVol(testPool, testImage) {
		t.Error("the shared base image was destroyed")
	}
}

// The domain is the only handle a retry has on the volumes. Undefining it first
// and then failing on storage orphans the disk permanently.
func TestDeleteRemovesStorageBeforeUndefining(t *testing.T) {
	p, f := newFakeProvider(t)
	d := seedMachine(t, f, testPool)

	if err := p.Delete(t.Context(), formatUUID(d.dom.UUID)); err != nil {
		t.Fatalf("Delete: %v", err)
	}
	undefine := slices.Index(f.calls, "DomainUndefineFlags")
	reversed := slices.Clone(f.calls)
	slices.Reverse(reversed)
	lastDelete := len(f.calls) - 1 - slices.Index(reversed, "StorageVolDelete")
	if lastDelete >= len(f.calls) || undefine < lastDelete {
		t.Errorf("calls = %v; want every volume deleted before the domain is undefined", f.calls)
	}
}

func TestDeleteKeepsTheDomainWhenItsStorageCannotBeRemoved(t *testing.T) {
	for name, failing := range map[string]string{
		"volume lookup": lookupVolByName + ":" + rootVolumeName("worker-1"),
		"volume delete": "StorageVolDelete:" + rootVolumeName("worker-1"),
		// A pool stopped or undefined between the lookup and the delete leaves
		// the volume's fate unknown. Only "no such volume" is gone.
		"pool stops before the delete":    "StorageVolDelete:" + rootVolumeName("worker-1"),
		"pool vanishes before the delete": "StorageVolDelete:" + rootVolumeName("worker-1"),
	} {
		t.Run(name, func(t *testing.T) {
			p, f := newFakeProvider(t)
			d := seedMachine(t, f, testPool)
			injected := errInjected
			switch name {
			case "pool stops before the delete":
				injected = lvErr(golibvirt.ErrOperationInvalid)
			case "pool vanishes before the delete":
				injected = lvErr(golibvirt.ErrNoStoragePool)
			}
			f.errs[failing] = injected

			if err := p.Delete(t.Context(), formatUUID(d.dom.UUID)); !errors.Is(err, injected) {
				t.Fatalf("Delete = %v, want the injected failure", err)
			}
			if _, ok := f.domains["worker-1"]; !ok {
				t.Error("the domain was undefined while its disk remained; a retry can no longer find it")
			}
		})
	}
}

// A teardown that fails after the destroy is retried with the domain still
// defined. If it kept autostart, a host reboot in between would boot a machine
// Cluster API already deleted, and its kubelet would rejoin.
//
// Cleared after the destroy, not before: libvirt changes autostart under a
// domain job, which a hung guest's monitor can hold; the destroy kills QEMU
// without waiting for it.
func TestDeleteClearsAutostartBetweenTheDestroyAndTheStorage(t *testing.T) {
	p, f := newFakeProvider(t)
	d := seedMachine(t, f, testPool)
	d.autostart = true
	f.errs["StorageVolDelete:"+rootVolumeName(testSpec().Name)] = errInjected

	if err := p.Delete(t.Context(), formatUUID(d.dom.UUID)); !errors.Is(err, errInjected) {
		t.Fatalf("Delete = %v, want the injected failure", err)
	}
	if _, ok := f.domains[testSpec().Name]; !ok {
		t.Fatal("the domain was undefined while its disk remained")
	}
	if d.autostart {
		t.Error("a half-deleted domain kept autostart; a host reboot would start it again")
	}
	destroy, clear := slices.Index(f.calls, "DomainDestroy"), slices.Index(f.calls, "DomainSetAutostart")
	volume := slices.Index(f.calls, "StorageVolDelete")
	if destroy < 0 || clear < destroy || volume < clear {
		t.Errorf("calls = %v; want destroy, then autostart cleared, then storage", f.calls)
	}
}

// Failing to clear it stops the teardown before any storage is touched, so the
// retry finds the disks and the definition exactly as they were.
func TestDeleteKeepsStorageWhenAutostartCannotBeCleared(t *testing.T) {
	for name, cause := range map[string]error{
		"backend fault": errInjected,
		// What a domain job held past libvirt's own wait looks like.
		"job timeout": lvErr(golibvirt.ErrOperationTimeout),
	} {
		t.Run(name, func(t *testing.T) {
			p, f := newFakeProvider(t)
			d := seedMachine(t, f, testPool)
			d.autostart = true
			f.errs["DomainSetAutostart"] = cause

			if err := p.Delete(t.Context(), formatUUID(d.dom.UUID)); !errors.Is(err, cause) {
				t.Fatalf("Delete = %v, want the injected failure", err)
			}
			if d.active {
				t.Error("the domain was left running; the destroy must not depend on autostart")
			}
			if _, ok := f.domains[testSpec().Name]; !ok {
				t.Error("the domain was undefined after clearing autostart failed")
			}
			if !f.hasVol(testPool, rootVolumeName(testSpec().Name)) || !f.hasVol(testPool, cidataVolumeName(testSpec().Name)) {
				t.Error("volumes were deleted after clearing autostart failed")
			}
		})
	}
}

// A redeploy with a different --libvirt-storage-pool must not strand a disk in
// the old one. Deletion follows the domain's own paths.
func TestDeleteReclaimsAMachineFromAPoolNoLongerConfigured(t *testing.T) {
	p, f := newFakeProvider(t)
	f.addPool("old-pool")
	d := seedMachine(t, f, "old-pool")

	if err := p.Delete(t.Context(), formatUUID(d.dom.UUID)); err != nil {
		t.Fatalf("Delete: %v", err)
	}
	if !machineGone(f, "old-pool") {
		t.Error("the machine's volumes in the previously configured pool survived")
	}
}

// A stopped pool hides its volumes: the path lookup reports not-found, which is
// indistinguishable from already reclaimed. Undefining the domain then throws
// away the only handle a retry had on both disks.
func TestDeleteKeepsTheDomainWhenItsPoolIsStopped(t *testing.T) {
	p, f := newFakeProvider(t)
	d := seedMachine(t, f, testPool)
	f.pools[testPool].active = false

	err := p.Delete(t.Context(), formatUUID(d.dom.UUID))
	if err == nil {
		t.Fatal("Delete reported success while the machine's disks were unreachable")
	}
	if !strings.Contains(err.Error(), testPool) {
		t.Errorf("Delete = %v; want it to name the stopped pool an operator has to start", err)
	}
	if errors.Is(err, providers.ErrTerminal) {
		t.Errorf("Delete = %v; a stopped pool is fixed by starting it, so this is not terminal", err)
	}
	if _, ok := f.domains["worker-1"]; !ok {
		t.Error("the domain was undefined while its disks could not be reclaimed")
	}
	if !f.hasVol(testPool, rootVolumeName("worker-1")) || !f.hasVol(testPool, cidataVolumeName("worker-1")) {
		t.Error("a volume vanished from a pool that was not running")
	}

	// Once the pool runs again, the retry finishes the job.
	f.pools[testPool].active = true
	if err := p.Delete(t.Context(), formatUUID(d.dom.UUID)); err != nil {
		t.Fatalf("Delete after the pool started = %v", err)
	}
	if !machineGone(f, testPool) || !f.hasVol(testPool, testImage) {
		t.Error("the retry did not reclaim exactly the machine")
	}
}

// The pool's state is read from its own answer to the volume lookup, never
// from the list. Stopped when listed and started before it is asked -- what an
// operator does on reading the "not running" error -- it is reclaimed at once.
func TestDeleteReclaimsADiskWhosePoolStartsDuringTheCheck(t *testing.T) {
	for _, trigger := range []string{listPools, readPoolXML} {
		t.Run(trigger, func(t *testing.T) {
			p, f := newFakeProvider(t)
			d := seedMachine(t, f, testPool)
			f.pools[testPool].active = false
			f.hook = func(method string) {
				if method == trigger {
					f.mu.Lock()
					f.pools[testPool].active = true
					f.mu.Unlock()
				}
			}

			if err := p.Delete(t.Context(), formatUUID(d.dom.UUID)); err != nil {
				t.Fatalf("Delete = %v", err)
			}
			if !machineGone(f, testPool) || !f.hasVol(testPool, testImage) {
				t.Error("the domain was undefined over disks that became reachable mid-check")
			}
		})
	}
}

// The other direction: running when listed and stopped before it is asked.
// Its answer says stopped, and that keeps the domain, whatever the list said.
func TestDeleteKeepsTheDomainWhenItsPoolStopsDuringTheCheck(t *testing.T) {
	p, f := newFakeProvider(t)
	d := seedMachine(t, f, testPool)
	f.hook = func(method string) {
		if method == lookupVolByName {
			f.mu.Lock()
			f.pools[testPool].active = false
			f.mu.Unlock()
		}
	}

	err := p.Delete(t.Context(), formatUUID(d.dom.UUID))
	if err == nil || !strings.Contains(err.Error(), testPool) {
		t.Fatalf("Delete = %v; want a failure naming the pool that stopped", err)
	}
	if _, ok := f.domains["worker-1"]; !ok {
		t.Error("the domain was undefined while its pool was not running")
	}
	f.hook = nil
	f.pools[testPool].active = true
	if err := p.Delete(t.Context(), formatUUID(d.dom.UUID)); err != nil || !machineGone(f, testPool) {
		t.Errorf("Delete after the pool started = %v; want the machine reclaimed", err)
	}
}

// A stopped pool answers "operation invalid" for every name, so a volume that
// is already gone from it is no more provable than one still there.
func TestDeleteKeepsTheDomainWhenItsStoppedPoolMayHoldNothing(t *testing.T) {
	p, f := newFakeProvider(t)
	d := seedMachine(t, f, testPool)
	delete(f.pools[testPool].vols, rootVolumeName("worker-1"))
	delete(f.pools[testPool].vols, cidataVolumeName("worker-1"))
	f.pools[testPool].active = false

	if err := p.Delete(t.Context(), formatUUID(d.dom.UUID)); err == nil {
		t.Fatal("Delete succeeded over a stopped pool that cannot answer for its contents")
	}
	if _, ok := f.domains["worker-1"]; !ok {
		t.Error("the domain was undefined without proof its disks were gone")
	}
}

// A pool undefined and defined again between the list and the lookup -- an
// edit, possibly to another directory -- answers "no such pool" on the handle
// the list gave. That proves nothing, so the domain stays, and the retry asks
// the pool as it is now.
func TestDeleteKeepsTheDomainWhenItsPoolIsRedefinedDuringTheCheck(t *testing.T) {
	p, f := newFakeProvider(t)
	d := seedMachine(t, f, testPool)
	redefined := false
	f.hook = func(method string) {
		if method == lookupVolByName && !redefined {
			f.mu.Lock()
			f.redefinePool(testPool)
			redefined = true
			f.mu.Unlock()
		}
	}

	err := p.Delete(t.Context(), formatUUID(d.dom.UUID))
	if err == nil || !isNoStoragePool(err) {
		t.Fatalf("Delete = %v; want the pool's \"no such pool\" to keep the domain", err)
	}
	if _, ok := f.domains["worker-1"]; !ok {
		t.Error("the domain was undefined on an answer from a pool that no longer exists as listed")
	}
	if err := p.Delete(t.Context(), formatUUID(d.dom.UUID)); err != nil || !machineGone(f, testPool) {
		t.Errorf("Delete on the retry = %v; want the machine reclaimed", err)
	}
}

// A pool whose definition names no directory cannot be matched against the
// disk's path, so it cannot be ruled out -- unless its volumes are never host
// paths at all, in which case it cannot hold a disk a domain names by file.
// Running or stopped makes no difference: the list holds both, and neither
// state says which directory the pool would use.
func TestDeleteTreatsAPoolWithNoTargetPathByType(t *testing.T) {
	for name, tc := range map[string]struct {
		xml  string
		keep bool
	}{
		"dir pool with no path":       {`<pool type='dir'><name>odd</name></pool>`, true},
		"unrecognised type":           {`<pool type='newfangled'><name>odd</name></pool>`, true},
		"rbd, volumes never on host":  {`<pool type='rbd'><name>odd</name></pool>`, false},
		"gluster, volumes never host": {`<pool type='gluster'><name>odd</name></pool>`, false},
	} {
		for _, active := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s, running %v", name, active), func(t *testing.T) {
				p, f := newFakeProvider(t)
				d := seedMachine(t, f, testPool)
				delete(f.pools[testPool].vols, rootVolumeName("worker-1"))
				odd := f.addPool("odd")
				odd.active = active
				odd.xml = tc.xml

				err := p.Delete(t.Context(), formatUUID(d.dom.UUID))
				_, kept := f.domains["worker-1"]
				if tc.keep && (err == nil || !kept) {
					t.Errorf("Delete = %v, domain kept = %v; a pool that cannot be ruled out must keep it", err, kept)
				}
				if !tc.keep && (err != nil || kept) {
					t.Errorf("Delete = %v, domain kept = %v; this pool cannot hold the disk", err, kept)
				}
			})
		}
	}
}

// The rows of poolsOwningDir that a mutation once showed nothing pinned. Each
// must keep the domain.
func TestDeleteKeepsTheDomainWhenAStoppedPoolCannotBeRuledOut(t *testing.T) {
	for name, setup := range map[string]func(f *fakeLibvirt){
		// Undefine-then-define is an ordinary edit; the pool may be back with
		// the disk in a moment, so vanishing mid-check is not proof.
		"pool undefined before its XML is read": func(f *fakeLibvirt) {
			f.addPool("editing").active = false
			f.hook = func(method string) {
				if method == readPoolXML {
					f.mu.Lock()
					delete(f.pools, "editing")
					f.mu.Unlock()
				}
			}
		},
		"pool XML that does not parse": func(f *fakeLibvirt) {
			odd := f.addPool("odd")
			odd.active = false
			odd.xml = "<pool"
		},
		// Running pools are read too now: the list holds both states, and a
		// running pool that cannot be read cannot be ruled out either.
		"running pool XML that does not parse": func(f *fakeLibvirt) {
			f.addPool("odd").xml = "<pool"
		},
		// The disk's own pool, stopped, with its target spelled with a
		// trailing slash. The same directory, so it must still match.
		"own pool's target with a trailing slash": func(f *fakeLibvirt) {
			own := f.pools[testPool]
			own.active = false
			own.xml = "<pool type='dir'><name>" + testPool + "</name><target><path>" + own.dir + "/</path></target></pool>"
		},
	} {
		t.Run(name, func(t *testing.T) {
			p, f := newFakeProvider(t)
			d := seedMachine(t, f, testPool)
			if name != "own pool's target with a trailing slash" {
				delete(f.pools[testPool].vols, rootVolumeName("worker-1"))
			}
			setup(f)

			if err := p.Delete(t.Context(), formatUUID(d.dom.UUID)); err == nil {
				t.Error("Delete succeeded although a stopped pool could not be ruled out")
			}
			if _, ok := f.domains["worker-1"]; !ok {
				t.Error("the domain was undefined without proof its disk was gone")
			}
		})
	}
}

// Only a stopped pool that owns the disk's directory holds teardown up. One
// elsewhere on the host is no reason to keep a machine whose disks are gone.
func TestDeleteIgnoresAStoppedPoolThatDoesNotHoldTheDisk(t *testing.T) {
	p, f := newFakeProvider(t)
	d := seedMachine(t, f, testPool)
	delete(f.pools[testPool].vols, rootVolumeName("worker-1"))
	f.addPool("unrelated").active = false

	if err := p.Delete(t.Context(), formatUUID(d.dom.UUID)); err != nil {
		t.Fatalf("Delete = %v; an unrelated stopped pool must not block it", err)
	}
	if !machineGone(f, testPool) {
		t.Error("the machine was not reclaimed")
	}
}

// Pools that cannot be checked are no proof of reclamation. Keep the domain
// rather than guess.
func TestDeleteKeepsTheDomainWhenPoolsCannotBeChecked(t *testing.T) {
	for name, failing := range map[string]string{
		"pool listing": listPools,
		"pool XML":     readPoolXML,
	} {
		t.Run(name, func(t *testing.T) {
			p, f := newFakeProvider(t)
			d := seedMachine(t, f, testPool)
			f.pools[testPool].active = false
			f.errs[failing] = errInjected

			if err := p.Delete(t.Context(), formatUUID(d.dom.UUID)); !errors.Is(err, errInjected) {
				t.Fatalf("Delete = %v, want the injected failure", err)
			}
			if _, ok := f.domains["worker-1"]; !ok {
				t.Error("the domain was undefined without proof its disks were gone")
			}
		})
	}
}

func TestDeleteToleratesWhatIsAlreadyGone(t *testing.T) {
	for name, setup := range map[string]func(*fakeLibvirt, *fakeDomain){
		// DomainDestroy on a stopped domain reports invalid state.
		"domain already stopped": func(_ *fakeLibvirt, d *fakeDomain) { d.active = false },
		"root disk already reclaimed": func(f *fakeLibvirt, _ *fakeDomain) {
			delete(f.pools[testPool].vols, rootVolumeName("worker-1"))
		},
		"volume vanishes mid-delete": func(f *fakeLibvirt, _ *fakeDomain) {
			f.errs["StorageVolDelete"] = lvErr(golibvirt.ErrNoStorageVol)
		},
		// libvirt refuses autostart on a transient domain, which has none to
		// clear.
		"domain is transient": func(f *fakeLibvirt, _ *fakeDomain) {
			f.errs["DomainSetAutostart"] = lvErr(golibvirt.ErrOperationInvalid)
		},
		"domain vanishes mid-delete": func(f *fakeLibvirt, _ *fakeDomain) {
			f.errs["DomainSetAutostart"] = lvErr(golibvirt.ErrNoDomain)
			f.errs["DomainDestroy"] = lvErr(golibvirt.ErrNoDomain)
			f.errs["DomainUndefineFlags"] = lvErr(golibvirt.ErrNoDomain)
		},
	} {
		t.Run(name, func(t *testing.T) {
			p, f := newFakeProvider(t)
			d := seedMachine(t, f, testPool)
			setup(f, d)

			if err := p.Delete(t.Context(), formatUUID(d.dom.UUID)); err != nil {
				t.Fatalf("Delete = %v, want success", err)
			}
		})
	}
}

func TestDeleteReportsBackendFaults(t *testing.T) {
	for name, setup := range map[string]func(*fakeLibvirt, *fakeDomain){
		"lookup fails":       func(f *fakeLibvirt, _ *fakeDomain) { f.errs["DomainLookupByUUID"] = errInjected },
		"autostart fails":    func(f *fakeLibvirt, _ *fakeDomain) { f.errs["DomainSetAutostart"] = errInjected },
		"destroy fails":      func(f *fakeLibvirt, _ *fakeDomain) { f.errs["DomainDestroy"] = errInjected },
		"domain XML fails":   func(f *fakeLibvirt, _ *fakeDomain) { f.errs["DomainGetXMLDesc"] = errInjected },
		"undefine fails":     func(f *fakeLibvirt, _ *fakeDomain) { f.errs["DomainUndefineFlags"] = errInjected },
		"domain XML garbage": func(_ *fakeLibvirt, d *fakeDomain) { d.xml = "<domain" },
	} {
		t.Run(name, func(t *testing.T) {
			p, f := newFakeProvider(t)
			d := seedMachine(t, f, testPool)
			setup(f, d)

			err := p.Delete(t.Context(), formatUUID(d.dom.UUID))
			if err == nil {
				t.Fatal("Delete succeeded")
			}
			if errors.Is(err, providers.ErrNotFound) || errors.Is(err, providers.ErrTerminal) {
				t.Errorf("Delete = %v; a backend fault is neither absent nor terminal", err)
			}
		})
	}
}

// Deleting an absent machine is the end state teardown wants, and reporting
// otherwise wedges the finalizer.
func TestDeleteOfAnAbsentMachineSucceeds(t *testing.T) {
	p, _ := newFakeProvider(t)
	if err := p.Delete(t.Context(), "00000000-0000-0000-0000-0000000000ff"); err != nil {
		t.Fatalf("Delete = %v, want success", err)
	}
}

// Distinct from absent: the controller falls back to deleting by name.
func TestDeleteSignalsAnIDThatCanNeverResolve(t *testing.T) {
	p, f := newFakeProvider(t)
	if err := p.Delete(t.Context(), "not-a-uuid"); !errors.Is(err, providers.ErrInvalidID) {
		t.Fatalf("Delete = %v, want ErrInvalidID", err)
	}
	if f.called("DomainLookupByUUID") != 0 {
		t.Error("an unparseable ID was sent to libvirt")
	}
}

func TestDeleteByNameReclaimsADefinedMachine(t *testing.T) {
	p, f := newFakeProvider(t)
	seedMachine(t, f, testPool)

	if err := p.DeleteByName(t.Context(), "worker-1", ""); err != nil {
		t.Fatalf("DeleteByName: %v", err)
	}
	if !machineGone(f, testPool) {
		t.Error("the machine survived")
	}
}

// Create can crash between allocating volumes and defining the domain. The
// sweep has to find both volumes in whichever pool holds them, or the
// finalizer is released over an orphaned disk.
func TestDeleteByNameSweepsDomainlessLeftoversFromEveryPool(t *testing.T) {
	p, f := newFakeProvider(t)
	old := f.addPool("old-pool", rootVolumeName("worker-1"), cidataVolumeName("worker-1"), rootVolumeName("worker-2"))

	if err := p.DeleteByName(t.Context(), "worker-1", ""); err != nil {
		t.Fatalf("DeleteByName: %v", err)
	}
	if f.hasVol("old-pool", rootVolumeName("worker-1")) || f.hasVol("old-pool", cidataVolumeName("worker-1")) {
		t.Errorf("leftovers survived the sweep: %v", old.vols)
	}
	if !f.hasVol("old-pool", rootVolumeName("worker-2")) || !f.hasVol(testPool, testImage) {
		t.Error("the sweep deleted a volume belonging to something else")
	}
}

// A stopped pool's contents cannot be listed. When it is the machine's own
// pool, the leftover could be there, so the sweep finishes what it can see and
// then fails naming it, rather than release the finalizer over a lost disk.
func TestDeleteByNameWaitsForTheMachinesOwnStoppedPool(t *testing.T) {
	p, f := newFakeProvider(t)
	f.pools[testPool].vols[rootVolumeName("worker-1")] = &fakeVol{}
	// Sorts before testPool, so a sweep that tripped over it would never reach
	// the running pool.
	own := f.addPool("archive", cidataVolumeName("worker-1"))
	own.active = false

	err := p.DeleteByName(t.Context(), "worker-1", "archive")
	if err == nil || !strings.Contains(err.Error(), "archive") {
		t.Fatalf("DeleteByName = %v; want a failure naming the machine's stopped pool", err)
	}
	if errors.Is(err, providers.ErrTerminal) {
		t.Errorf("DeleteByName = %v; starting the pool fixes this, so it is not terminal", err)
	}
	if f.hasVol(testPool, rootVolumeName("worker-1")) {
		t.Error("the leftover in the running pool was not swept")
	}
	if !f.hasVol("archive", cidataVolumeName("worker-1")) {
		t.Error("a volume vanished from a pool that was not running")
	}

	own.active = true
	if err := p.DeleteByName(t.Context(), "worker-1", "archive"); err != nil {
		t.Fatalf("DeleteByName after the pool started = %v", err)
	}
	if f.hasVol("archive", cidataVolumeName("worker-1")) {
		t.Error("the retry did not sweep the pool once it ran")
	}
}

// The controller sweeps after every deletion. A stopped pool that is not the
// machine's must not hold that up, or one idle pool anywhere on the host keeps
// every machine in Deleting and stalls scale-down and cluster deletion.
func TestDeleteByNameSkipsSomeoneElsesStoppedPool(t *testing.T) {
	p, f := newFakeProvider(t)
	f.pools[testPool].vols[rootVolumeName("worker-1")] = &fakeVol{}
	f.addPool("archive", "unrelated.qcow2").active = false

	if err := p.DeleteByName(t.Context(), "worker-1", testPool); err != nil {
		t.Fatalf("DeleteByName = %v; an unrelated stopped pool must not block it", err)
	}
	if f.hasVol(testPool, rootVolumeName("worker-1")) {
		t.Error("the leftover in the machine's pool was not swept")
	}
	if !f.hasVol("archive", "unrelated.qcow2") {
		t.Error("the sweep touched a pool that was not running")
	}
}

// A machine whose cluster named no pool was built in the configured one, so
// that is the pool the sweep must not give up on.
func TestDeleteByNameTakesTheConfiguredPoolAsTheMachinesOwn(t *testing.T) {
	p, f := newFakeProvider(t)
	f.pools[testPool].active = false

	err := p.DeleteByName(t.Context(), "worker-1", "")
	if err == nil || !strings.Contains(err.Error(), testPool) {
		t.Fatalf("DeleteByName = %v; want a failure naming the configured pool", err)
	}

	// With no pool known at all, nothing marks a stopped pool as the one that
	// matters, and every one is skipped.
	p.cfg.StoragePool = ""
	if err := p.DeleteByName(t.Context(), "worker-1", ""); err != nil {
		t.Fatalf("DeleteByName with no pool known = %v, want success", err)
	}
}

// Someone else's pool undefined between the list and the volume lookup has
// taken any way of reaching its volumes with it, and is skipped.
func TestDeleteByNameSkipsAnotherPoolUndefinedMidSweep(t *testing.T) {
	p, f := newFakeProvider(t)
	f.addPool("going", rootVolumeName("worker-1"))
	f.addPool(otherPool, cidataVolumeName("worker-1"))
	f.hook = func(method string) {
		if method != lookupVolByName {
			return
		}
		f.mu.Lock()
		defer f.mu.Unlock()
		delete(f.pools, "going")
	}

	if err := p.DeleteByName(t.Context(), "worker-1", testPool); err != nil {
		t.Fatalf("DeleteByName = %v, want success", err)
	}
	if f.hasVol(otherPool, cidataVolumeName("worker-1")) {
		t.Error("the pool after the vanished one was not swept")
	}
}

// The machine's own pool undefined between looking it up and asking it for a
// volume has answered nothing: the call keeps, and the retry, finding no such
// pool, lets go.
func TestDeleteByNameRetriesWhenItsPoolIsUndefinedMidSweep(t *testing.T) {
	p, f := newFakeProvider(t)
	f.addPool("going", rootVolumeName("worker-1"))
	f.hook = func(method string) {
		if method != lookupVolByName {
			return
		}
		f.mu.Lock()
		defer f.mu.Unlock()
		delete(f.pools, "going")
	}

	if err := p.DeleteByName(t.Context(), "worker-1", "going"); err == nil || !isNoStoragePool(err) {
		t.Fatalf("DeleteByName = %v; want the vanished pool to keep the finalizer for one retry", err)
	}
	if err := p.DeleteByName(t.Context(), "worker-1", "going"); err != nil {
		t.Fatalf("DeleteByName on the retry = %v; an undefined pool is let go", err)
	}
}

// Re-defined in that gap -- an edit -- it may hold the leftover, and the old
// handle cannot say. The call keeps; the retry asks the pool as it is now.
func TestDeleteByNameRetriesWhenItsPoolIsRedefinedMidSweep(t *testing.T) {
	p, f := newFakeProvider(t)
	f.addPool("editing", rootVolumeName("worker-1"))
	redefined := false
	f.hook = func(method string) {
		if method != lookupVolByName || redefined {
			return
		}
		f.mu.Lock()
		defer f.mu.Unlock()
		f.redefinePool("editing")
		redefined = true
	}

	err := p.DeleteByName(t.Context(), "worker-1", "editing")
	if err == nil || !strings.Contains(err.Error(), rootVolumeName("worker-1")) {
		t.Fatalf("DeleteByName = %v; want the root volume's check to refuse the re-defined pool", err)
	}
	if err := p.DeleteByName(t.Context(), "worker-1", "editing"); err != nil {
		t.Fatalf("DeleteByName on the retry = %v", err)
	}
	if f.hasVol("editing", rootVolumeName("worker-1")) {
		t.Error("the retry did not sweep the re-defined pool")
	}
}

// Another pool that stops between the list and its lookup, or is re-defined,
// is skipped like any pool that is not running: a leftover there could only
// exist if the pool configuration changed between Create and a crash.
func TestDeleteByNameSkipsAnotherPoolThatChangesMidSweep(t *testing.T) {
	for name, change := range map[string]func(f *fakeLibvirt){
		poolStops:      func(f *fakeLibvirt) { f.pools["changing"].active = false },
		"is redefined": func(f *fakeLibvirt) { f.redefinePool("changing") },
	} {
		t.Run(name, func(t *testing.T) {
			p, f := newFakeProvider(t)
			f.addPool("changing", rootVolumeName("worker-1"))
			// After the list: the hook runs before each call, so the change
			// lands at the first volume lookup once the list has been taken.
			listed, changed := false, false
			f.hook = func(method string) {
				f.mu.Lock()
				defer f.mu.Unlock()
				switch {
				case method == listPools:
					listed = true
				case method == lookupVolByName && listed && !changed:
					change(f)
					changed = true
				}
			}

			if err := p.DeleteByName(t.Context(), "worker-1", testPool); err != nil {
				t.Fatalf("DeleteByName = %v, want success", err)
			}
			if !changed {
				t.Fatal("the pool never changed after the list; the test proves nothing")
			}
		})
	}
}

// The machine's own pool is asked directly, by name, so there is no list for
// it to slip between. Started just before it is asked, it is swept at once.
func TestDeleteByNameSweepsItsPoolStartedJustBeforeItIsAsked(t *testing.T) {
	p, f := newFakeProvider(t)
	f.pools[testPool].vols[rootVolumeName("worker-1")] = &fakeVol{}
	f.pools[testPool].active = false
	f.hook = func(method string) {
		if method == "StoragePoolLookupByName" {
			f.mu.Lock()
			f.pools[testPool].active = true
			f.mu.Unlock()
		}
	}

	if err := p.DeleteByName(t.Context(), "worker-1", testPool); err != nil {
		t.Fatalf("DeleteByName = %v", err)
	}
	if f.hasVol(testPool, rootVolumeName("worker-1")) {
		t.Error("the leftover in the pool started before it was asked was not swept")
	}
}

// A machine's pool that has been undefined holds nothing libvirt can reach, so
// it is no reason to keep the finalizer.
func TestDeleteByNameLetsGoOfAnUndefinedOwnPool(t *testing.T) {
	p, _ := newFakeProvider(t)
	if err := p.DeleteByName(t.Context(), "worker-1", "long-gone"); err != nil {
		t.Fatalf("DeleteByName = %v, want success", err)
	}
}

// Whether the machine's pool still exists decides between sweeping it and
// letting go. Not knowing is not proof it is gone.
func TestDeleteByNameFailsWhenItsPoolCannotBeLookedUp(t *testing.T) {
	p, f := newFakeProvider(t)
	f.pools[testPool].active = false
	f.errs["StoragePoolLookupByName:"+testPool] = errInjected

	if err := p.DeleteByName(t.Context(), "worker-1", testPool); !errors.Is(err, errInjected) {
		t.Fatalf("DeleteByName = %v, want the injected failure", err)
	}
}

func TestDeleteByNameOfNothingSucceeds(t *testing.T) {
	p, _ := newFakeProvider(t)
	if err := p.DeleteByName(t.Context(), "worker-1", ""); err != nil {
		t.Fatalf("DeleteByName = %v, want success", err)
	}
}

func TestDeleteByNameReportsBackendFaults(t *testing.T) {
	root := rootVolumeName("worker-1")
	for name, tc := range map[string]struct {
		failing string
		// in is the pool the leftover sits in; the machine's own is testPool.
		in string
	}{
		"domain lookup": {"DomainLookupByName", testPool},
		// No settling for the machine's own pool: a leftover in another would
		// be missed and the finalizer released over it.
		"pool listing":               {listPools, otherPool},
		"own pool's volume lookup":   {lookupVolByName + ":" + root, testPool},
		"own pool's volume delete":   {"StorageVolDelete:" + root, testPool},
		"other pool's volume lookup": {lookupVolByName + ":" + root, otherPool},
		"other pool's volume delete": {"StorageVolDelete:" + root, otherPool},
	} {
		t.Run(name, func(t *testing.T) {
			p, f := newFakeProvider(t)
			f.addPool(otherPool)
			f.pools[tc.in].vols[root] = &fakeVol{}
			f.errs[tc.failing] = errInjected

			if err := p.DeleteByName(t.Context(), "worker-1", ""); !errors.Is(err, errInjected) {
				t.Fatalf("DeleteByName = %v, want the injected failure", err)
			}
			if !f.hasVol(tc.in, root) {
				t.Error("the volume was deleted despite the failure")
			}
		})
	}
}

// Running out of time while listing the other pools ends the call: it did not
// finish, so it must not report success and let the controller release the
// finalizer -- even though the machine's own pool was already swept.
func TestDeleteByNameReturnsCancellationDuringThePoolList(t *testing.T) {
	p, f := newFakeProvider(t)
	release := make(chan struct{})
	t.Cleanup(func() { close(release) })
	var lists atomic.Int32
	f.hook = func(method string) {
		if method == listPools && lists.Add(1) == 1 {
			<-release
		}
	}

	ctx, cancel := context.WithTimeout(t.Context(), 100*time.Millisecond)
	defer cancel()
	if err := p.DeleteByName(ctx, "worker-1", ""); err != context.DeadlineExceeded {
		t.Fatalf("DeleteByName = %v, want context.DeadlineExceeded itself", err)
	}
	if f.called("StoragePoolLookupByName") != 1 {
		t.Error("the machine's own pool was not asked before the list")
	}
}
func TestDeleteByNameReturnsCancellationUnwrapped(t *testing.T) {
	p, f := newFakeProvider(t)
	f.stall(t, "DomainLookupByName")

	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Millisecond)
	defer cancel()
	if err := p.DeleteByName(ctx, "worker-1", ""); err != context.DeadlineExceeded {
		t.Fatalf("DeleteByName = %v, want context.DeadlineExceeded itself", err)
	}
}

// StoragePoolHoldsNone answers true only on proof. Each row is a case the
// controller would act on: true lets it give up a recorded pool, so a wrong
// true would build a machine in one pool while its leftovers sit in another.
func TestStoragePoolHoldsNone(t *testing.T) {
	root, cidata := rootVolumeName("worker-1"), cidataVolumeName("worker-1")
	for name, tc := range map[string]struct {
		setup func(f *fakeLibvirt)
		want  bool
	}{
		"pool not defined":         {func(f *fakeLibvirt) {}, true},
		"running, holds neither":   {func(f *fakeLibvirt) { f.addPool("rec", "someone-else.qcow2") }, true},
		"running, holds the root":  {func(f *fakeLibvirt) { f.addPool("rec", root) }, false},
		"running, holds the ISO":   {func(f *fakeLibvirt) { f.addPool("rec", cidata) }, false},
		"stopped, cannot be asked": {func(f *fakeLibvirt) { f.addPool("rec").active = false }, false},
		"re-defined between the pool and volume lookups": {func(f *fakeLibvirt) {
			f.addPool("rec")
			f.hook = func(method string) {
				if method == lookupVolByName {
					f.mu.Lock()
					f.redefinePool("rec")
					f.mu.Unlock()
				}
			}
		}, false},
		"undefined between the pool and volume lookups": {func(f *fakeLibvirt) {
			f.addPool("rec")
			f.hook = func(method string) {
				if method == lookupVolByName {
					f.mu.Lock()
					delete(f.pools, "rec")
					f.mu.Unlock()
				}
			}
		}, false},
	} {
		t.Run(name, func(t *testing.T) {
			p, f := newFakeProvider(t)
			tc.setup(f)
			got, err := p.StoragePoolHoldsNone(t.Context(), "rec", "worker-1")
			if err != nil {
				t.Fatalf("StoragePoolHoldsNone = %v", err)
			}
			if got != tc.want {
				t.Errorf("StoragePoolHoldsNone = %v, want %v", got, tc.want)
			}
		})
	}
}

// A failure to ask is an error, not an answer: the caller keeps the record.
func TestStoragePoolHoldsNoneReportsFailuresToAsk(t *testing.T) {
	for name, failing := range map[string]string{
		"pool lookup":   "StoragePoolLookupByName",
		"volume lookup": lookupVolByName + ":" + cidataVolumeName("worker-1"),
	} {
		t.Run(name, func(t *testing.T) {
			p, f := newFakeProvider(t)
			f.addPool("rec")
			f.errs[failing] = errInjected
			got, err := p.StoragePoolHoldsNone(t.Context(), "rec", "worker-1")
			if !errors.Is(err, errInjected) || got {
				t.Fatalf("StoragePoolHoldsNone = %v, %v; want false and the injected failure", got, err)
			}
		})
	}
}

func TestStoragePoolHoldsNoneReturnsCancellationUnwrapped(t *testing.T) {
	p, f := newFakeProvider(t)
	f.stall(t, "StoragePoolLookupByName")
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Millisecond)
	defer cancel()
	if _, err := p.StoragePoolHoldsNone(ctx, "rec", "worker-1"); err != context.DeadlineExceeded {
		t.Fatalf("StoragePoolHoldsNone = %v, want context.DeadlineExceeded itself", err)
	}
}

// A disk whose directory no pool owns is in nothing libvirt can reach -- its
// pool undefined with the files left behind, or deleted by an earlier attempt
// that then failed to undefine. Keeping the domain for it would wait with no
// defined end, so it is gone, and the domain goes.
func TestDeleteTakesADiskInNoPoolAsGone(t *testing.T) {
	p, f := newFakeProvider(t)
	f.addPool("abandoned")
	d := seedMachine(t, f, "abandoned")
	delete(f.pools, "abandoned")

	if err := p.Delete(t.Context(), formatUUID(d.dom.UUID)); err != nil {
		t.Fatalf("Delete = %v, want success", err)
	}
	if _, ok := f.domains["worker-1"]; ok {
		t.Error("the domain was kept for a disk no pool can reach")
	}
}

// Every pool that owns the directory is asked, not only the first. libvirt
// refuses two dir pools on one target, but nothing here may rely on that.
func TestDeleteAsksEveryPoolOwningTheDirectory(t *testing.T) {
	for name, tc := range map[string]struct {
		twinActive bool
		wantErr    bool
	}{
		"twin running, holds the root": {true, false},
		"twin stopped":                 {false, true},
	} {
		t.Run(name, func(t *testing.T) {
			p, f := newFakeProvider(t)
			d := seedMachine(t, f, testPool)
			// Sorts after testPool, so a loop asking only the first owner
			// would never reach it.
			twin := f.addPool("zz-twin")
			twin.dir = f.pools[testPool].dir
			twin.active = tc.twinActive
			// The root has moved to the twin; the owner listed first no
			// longer holds it.
			delete(f.pools[testPool].vols, rootVolumeName("worker-1"))
			twin.vols[rootVolumeName("worker-1")] = &fakeVol{}

			err := p.Delete(t.Context(), formatUUID(d.dom.UUID))
			if tc.wantErr {
				if err == nil || !strings.Contains(err.Error(), "zz-twin") {
					t.Fatalf("Delete = %v; want the stopped twin to keep the domain", err)
				}
				return
			}
			if err != nil {
				t.Fatalf("Delete = %v", err)
			}
			if f.hasVol("zz-twin", rootVolumeName("worker-1")) {
				t.Error("the second pool owning the directory was never asked")
			}
		})
	}
}

// Found by name, a domain is reclaimed and then swept too. Reclaiming through
// the domain can find nothing while a volume is still reachable by name -- here
// the pool was re-defined under another spelling of its directory -- and a
// caller that came by name has no later sweep to catch it.
func TestDeleteByNameSweepsAfterReclaimingADefinedMachine(t *testing.T) {
	p, f := newFakeProvider(t)
	seedMachine(t, f, testPool)
	own := f.pools[testPool]
	own.xml = "<pool type='dir'><name>" + testPool + "</name><target><path>/srv/other-spelling</path></target></pool>"

	if err := p.DeleteByName(t.Context(), "worker-1", testPool); err != nil {
		t.Fatalf("DeleteByName = %v", err)
	}
	if !machineGone(f, testPool) {
		t.Error("a volume reachable by name survived because the domain's path matched no pool")
	}
	if !f.hasVol(testPool, testImage) {
		t.Error("the sweep took the base image")
	}
}

// The machine's own pool, let go as undefined, then defined again before the
// list: libvirt has shown it is back, so it is asked with the own pool's rules
// -- stopped keeps, running is swept -- not skipped as someone else's.
func TestDeleteByNameAsksItsPoolWhenItReturnsMidSweep(t *testing.T) {
	for name, active := range map[string]bool{"back stopped": false, "back running": true} {
		t.Run(name, func(t *testing.T) {
			p, f := newFakeProvider(t)
			back := f.addPool("returning", rootVolumeName("worker-1"))
			back.active = active
			delete(f.pools, "returning")
			f.hook = func(method string) {
				if method == listPools {
					f.mu.Lock()
					f.pools["returning"] = back
					f.mu.Unlock()
				}
			}

			err := p.DeleteByName(t.Context(), "worker-1", "returning")
			if !active {
				if err == nil || !strings.Contains(err.Error(), "returning") {
					t.Fatalf("DeleteByName = %v; want the returned, stopped pool to keep the finalizer", err)
				}
				return
			}
			if err != nil {
				t.Fatalf("DeleteByName = %v", err)
			}
			if f.hasVol("returning", rootVolumeName("worker-1")) {
				t.Error("the leftover in the pool that came back was not swept")
			}
		})
	}
}

// A delete that fails in someone else's pool is not a pool that could not be
// searched: the lookup had found the leftover, so the call fails and the
// finalizer stays -- whatever the code, including the two a stopped or
// vanished pool answers a lookup with.
func TestDeleteByNameKeepsWhenADeleteFailsInAnotherPool(t *testing.T) {
	root := rootVolumeName("worker-1")
	for name, code := range map[string]golibvirt.ErrorNumber{
		"operation invalid": golibvirt.ErrOperationInvalid,
		"no such pool":      golibvirt.ErrNoStoragePool,
	} {
		t.Run(name, func(t *testing.T) {
			p, f := newFakeProvider(t)
			f.addPool(otherPool, root)
			f.errs["StorageVolDelete:"+root] = lvErr(code)

			err := p.DeleteByName(t.Context(), "worker-1", testPool)
			if err == nil {
				t.Fatal("DeleteByName succeeded over a leftover it found and could not delete")
			}
			if !f.hasVol(otherPool, root) {
				t.Fatal("the test setup is wrong: the leftover was deleted")
			}
		})
	}
}

// The same failure on the machine's own pool or through the domain keeps, as
// before, and is not reported as a stopped pool -- the operator would be sent
// to start a pool that is running.
func TestAFailedDeleteIsNotReportedAsAStoppedPool(t *testing.T) {
	root := rootVolumeName("worker-1")
	t.Run("through the domain", func(t *testing.T) {
		p, f := newFakeProvider(t)
		d := seedMachine(t, f, testPool)
		f.errs["StorageVolDelete:"+root] = lvErr(golibvirt.ErrOperationInvalid)
		err := p.Delete(t.Context(), formatUUID(d.dom.UUID))
		if err == nil || strings.Contains(err.Error(), "is not running") {
			t.Fatalf("Delete = %v; want a failure that does not blame a stopped pool", err)
		}
	})
	t.Run("own pool sweep", func(t *testing.T) {
		p, f := newFakeProvider(t)
		f.pools[testPool].vols[root] = &fakeVol{}
		f.errs["StorageVolDelete:"+root] = lvErr(golibvirt.ErrOperationInvalid)
		err := p.DeleteByName(t.Context(), "worker-1", testPool)
		if err == nil || strings.Contains(err.Error(), "is not running") {
			t.Fatalf("DeleteByName = %v; want a failure that does not blame a stopped pool", err)
		}
	})
}

// The machine's pool coming back stopped mid-sweep keeps the finalizer, but
// does not stop the pools listed after it from being swept: what can be
// reclaimed now is.
func TestDeleteByNameSweepsOnPastItsReturnedStoppedPool(t *testing.T) {
	p, f := newFakeProvider(t)
	// "a-returning" sorts before "zz-other", so the own pool's keep comes
	// first in the loop.
	back := f.addPool("a-returning")
	back.active = false
	delete(f.pools, "a-returning")
	f.addPool("zz-other", rootVolumeName("worker-1"))
	f.hook = func(method string) {
		if method == listPools {
			f.mu.Lock()
			f.pools["a-returning"] = back
			f.mu.Unlock()
		}
	}

	err := p.DeleteByName(t.Context(), "worker-1", "a-returning")
	if err == nil || !strings.Contains(err.Error(), "a-returning") {
		t.Fatalf("DeleteByName = %v; want the returned, stopped pool to keep the finalizer", err)
	}
	if f.hasVol("zz-other", rootVolumeName("worker-1")) {
		t.Error("the pool listed after the returned own pool was not swept")
	}
}

// Another pool that has already yielded one of the machine's volumes is where
// leftovers are. If it then stops (or vanishes) before the second lookup, the
// sweep keeps rather than skipping a volume that may well be there.
func TestDeleteByNameKeepsWhenAPoolThatHeldALeftoverStopsMidSweep(t *testing.T) {
	root, iso := rootVolumeName("worker-1"), cidataVolumeName("worker-1")
	for name, change := range map[string]func(f *fakeLibvirt){
		poolStops:   func(f *fakeLibvirt) { f.pools[otherPool].active = false },
		"redefined": func(f *fakeLibvirt) { f.redefinePool(otherPool) },
	} {
		t.Run(name, func(t *testing.T) {
			p, f := newFakeProvider(t)
			f.addPool(otherPool, root, iso)
			deleted := false
			f.hook = func(method string) {
				if method == "StorageVolDelete" {
					deleted = true
					return
				}
				if deleted && method == lookupVolByName {
					f.mu.Lock()
					change(f)
					f.mu.Unlock()
					deleted = false
				}
			}
			err := p.DeleteByName(t.Context(), "worker-1", testPool)
			if err == nil {
				t.Fatal("DeleteByName succeeded although the pool that held one leftover could not be asked for the other")
			}
		})
	}
}

// A pool that answered one lookup -- here "no such volume" for the root disk --
// and then cannot be searched for the ISO changed during the sweep. It keeps
// for a retry rather than being skipped as an idle pool.
func TestDeleteByNameKeepsWhenAPoolThatAnsweredStopsMidSweep(t *testing.T) {
	root, iso := rootVolumeName("worker-1"), cidataVolumeName("worker-1")
	for name, change := range map[string]func(f *fakeLibvirt){
		poolStops:   func(f *fakeLibvirt) { f.pools[otherPool].active = false },
		"redefined": func(f *fakeLibvirt) { f.redefinePool(otherPool) },
	} {
		t.Run(name, func(t *testing.T) {
			p, f := newFakeProvider(t)
			f.addPool(otherPool, iso)
			f.afterVolLookup = func(pool, vol string) {
				if pool == otherPool && vol == root {
					change(f)
					f.afterVolLookup = nil
				}
			}
			err := p.DeleteByName(t.Context(), "worker-1", testPool)
			if err == nil {
				t.Fatal("DeleteByName succeeded although the pool changed between its two lookups")
			}
			if !f.hasVol(otherPool, iso) {
				t.Fatal("the test setup is wrong: the ISO was deleted")
			}
		})
	}
}

// The machine's pool answered "no such volume" by name, then -- re-pointed at
// its old target -- holds the machine's disk by the time it is listed. It is
// asked again through the listed handle, so the disk is reclaimed rather than
// the earlier answer settling the sweep.
func TestDeleteByNameAsksItsPoolAgainAfterTheList(t *testing.T) {
	root := rootVolumeName("worker-1")
	p, f := newFakeProvider(t)
	f.hook = func(method string) {
		if method == listPools {
			f.mu.Lock()
			f.pools[testPool].vols[root] = &fakeVol{}
			f.mu.Unlock()
		}
	}
	if err := p.DeleteByName(t.Context(), "worker-1", testPool); err != nil {
		t.Fatalf("DeleteByName = %v", err)
	}
	if f.hasVol(testPool, root) {
		t.Fatal("the disk that reappeared in the machine's own pool was not reclaimed")
	}
}
