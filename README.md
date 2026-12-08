# cluster-api-provider-hydra

[![Tests](https://github.com/Petatron/cluster-api-provider-hydra/actions/workflows/test.yml/badge.svg?branch=main)](https://github.com/Petatron/cluster-api-provider-hydra/actions/workflows/test.yml)
[![Lint](https://github.com/Petatron/cluster-api-provider-hydra/actions/workflows/lint.yml/badge.svg?branch=main)](https://github.com/Petatron/cluster-api-provider-hydra/actions/workflows/lint.yml)
[![Verify](https://github.com/Petatron/cluster-api-provider-hydra/actions/workflows/verify.yml/badge.svg?branch=main)](https://github.com/Petatron/cluster-api-provider-hydra/actions/workflows/verify.yml)
[![Coverage](https://codecov.io/gh/Petatron/cluster-api-provider-hydra/branch/main/graph/badge.svg)](https://codecov.io/gh/Petatron/cluster-api-provider-hydra)
[![Cluster API](https://img.shields.io/badge/Cluster%20API-v1.14%20%C2%B7%20contract%20v1beta2-326CE5?logo=kubernetes&logoColor=white)](https://cluster-api.sigs.k8s.io/)
[![License](https://img.shields.io/badge/License-Apache%202.0-blue.svg)](./LICENSE)

A [Cluster API](https://cluster-api.sigs.k8s.io/) **infrastructure provider** for Hydra. It
reconciles Cluster API `Machine` objects into real machines on an on-prem hypervisor, starting with
libvirt/KVM.

> **Status: early, but running.** The API types are defined, the libvirt backend provisions
> machines from CABPK bootstrap data, and the provider has been deployed against a real hypervisor
> — a `HydraCluster` verifies there and its `Cluster` reports `InfrastructureReady`. What has not
> been proven end to end yet is `MachineDeployment` scale-out on that hardware. See
> [Roadmap](#roadmap).

Design documents live in Notion under **Project Hydra**; execution is tracked in Linear under the
`PET` project.

## What this provider is responsible for

Cluster API splits cluster lifecycle across several providers. This one owns only the
**infrastructure** half for Hydra:

| Concern | Owner |
|---|---|
| `Cluster` / `Machine` / `MachineDeployment` lifecycle | Cluster API core |
| Turning a `Machine` into a bootable VM | **this provider** |
| Generating bootstrap data (cloud-init) | Kubeadm Bootstrap Provider (CABPK) |
| Control-plane lifecycle | Kubeadm Control Plane Provider (KCP) |
| Deciding how many machines are needed | Cluster Autoscaler |

The deliberate consequence: this provider does **not** implement its own machine lifecycle,
scaling logic, or bootstrap mechanism. It implements the Cluster API infrastructure contract and
nothing more.

## API

```
infrastructure.cluster.x-k8s.io/v1alpha1
├── HydraCluster          — one cluster's infrastructure, backing one CAPI Cluster
├── HydraMachine          — one infrastructure machine, backing one CAPI Machine
└── HydraMachineTemplate  — the template a MachineDeployment stamps machines from
```

### HydraCluster

```yaml
apiVersion: infrastructure.cluster.x-k8s.io/v1alpha1
kind: HydraCluster
spec:
  controlPlaneEndpoint:      # supplied, not produced — see below
    host: 192.168.16.10
    port: 6443
  storagePool: k8s-workers   # where machine disks are created, and where the base image lives
  baseImage:                 # inherited by machines that name no image
    name: hydra-node-ubuntu-24.04-k8s-v1.35.3-1-amd64.qcow2
  networks:                  # inherited by machines that name no networks
    - name: br0
status:
  initialization:
    provisioned: true        # contract: gates machine creation for the whole cluster
  conditions: []             # a "Ready" condition mirrors to Cluster.InfrastructureReady
```

A `Cluster` points at one of these through `spec.infrastructureRef`, which is what
makes it admissible at all — Cluster API rejects a `Cluster` carrying none of
`infrastructureRef`, `controlPlaneRef` or `topology`.

Meeting that contract is the smaller half of the type's job. `storagePool`,
`baseImage` and `networks` are the cluster-wide settings machines inherit when
they omit their own, resolving machine → cluster → manager flag. They were
process-wide manager flags before, which meant one pool and one default image for
every cluster a single controller managed; carrying them per cluster is the point
of the object. `storagePool` is fixed at creation including whether it is set at
all, since omitting it already selects the manager's pool — allowing it to be
added later would leave existing machines in one pool and every later machine in
another.

`controlPlaneEndpoint` is supplied by whoever writes the object rather than
produced by the provider. Providers that create the endpoint themselves — with a
load balancer or a VIP — are the ones expected to fill it in; Hydra creates
neither, so on a site network it only reports back what it is told. On a
`managedNetwork` the host may be left out: Hydra owns that network's DHCP range,
so it chooses the first address outside the range that is not the network,
gateway or broadcast address, and records it on the spec before reporting the
infrastructure provisioned. That choice assumes the network is this cluster's
alone, as one Hydra creates for it is; on a network shared with another cluster,
or an adopted one with static addresses outside its range, state the endpoint.
Immutable once set, whoever set it, and it cannot be removed: moving a live
cluster's API endpoint is not something a reconcile can carry out.

Its controller **verifies what it does not own, and creates only what the cluster
asked it to own**. The storage pool and the base image were there before it
looked and outlive it, so those it confirms and never touches — the pool is
running, the image is present in it — reporting through
`status.initialization.provisioned`, which gates machine creation. Both absences
fail every machine in the cluster identically, so checking once at cluster level
turns a late, repeated, per-machine confusion into a single condition raised
before anything is attempted.

The exception is `managedNetwork`. A cluster that declares one is asking Hydra to
own a network, so the provider creates it if it is absent and verifies it if it
is not — and even then it will not reconfigure the addressing of a network it
found, only refuse to use it. Deleting the cluster **removes the network only if
Hydra created it for that cluster and nothing uses it any more** (PET-41):

- A network Hydra defines records its owner, a random ID the cluster keeps in its
  `hydracluster.infrastructure.cluster.x-k8s.io/network-owner` annotation, in the
  network's own definition, beside the cluster's namespace/name; both must
  match. A network Hydra adopted carries no such record, and is never removed,
  nor is one made before records existed. A cluster recreated under the same
  name gets a new ID, so it does not inherit the old network.
- The cluster's deletion waits for every domain on the host -- Hydra's or not,
  running or stopped -- that still references the network. It does not wait for
  HydraMachines that have no domain: no machine is built while its HydraCluster
  is being deleted, so one that has not been built never will be, and one being
  built holds the network from resolving it until its domain is defined.
- A network another HydraCluster also declares is left alone.
- When no backend can be built for the cluster -- its credentials Secret is gone,
  as when a whole namespace is deleted, or no hypervisor is configured -- the
  network is left and the deletion is not held. So is a network on a hypervisor
  the cluster has since stopped naming. Remove those with `virsh net-destroy`
  and `virsh net-undefine`.
- A hypervisor that is configured but cannot be reached is retried, and the
  deletion waits, as it does while a domain still references the network; the
  HydraCluster's `Ready` condition (reason `Deleting`) says which. If the host
  is gone for good, or the domain is one you mean to keep, remove the finalizer
  `hydracluster.infrastructure.cluster.x-k8s.io/finalizer` by hand: the
  deletion completes and the network is left in place.

Every case that is not certain leaves the network in place: a leftover bridge is
the cheap mistake, and removing a network in use takes down every guest on it.

**A managed network is a routed network, and the route is yours to provide.**
The network exists only on its hypervisor. Cluster API's controllers must reach
the cluster's control-plane endpoint on it, so unless the management cluster runs
on that same hypervisor, you need two things:

- a route for the subnet via the hypervisor's site address, wherever the
  management cluster and anyone running `kubectl` against the cluster sit.
  Routing one block that holds every managed subnet on that hypervisor means
  setting this up once;
- the hypervisor's firewall forwarding TCP 6443 into that block. With UFW, for
  example, `ufw route allow proto tcp to 192.168.60.0/22 port 6443`. Replies
  pass as established traffic.

Hydra cannot do either: both are on your network, not on the hypervisor it
drives. Without them, the cluster builds and its API server answers from the
hypervisor, but Cluster API cannot reach it. The control plane never
initializes, the Cluster's `RemoteConnectionProbe` condition stays `False`, and
the `HydraClusterAPIUnreachable` alert fires.

Deliberately **not** here: how to reach the hypervisor. That is still a manager
flag, and moving it onto this object is PET-38, bundled with the switch to TLS.
It is left out rather than stubbed because a field the provider accepts and
ignores is worse than one that does not exist.

### HydraMachine

```yaml
apiVersion: infrastructure.cluster.x-k8s.io/v1alpha1
kind: HydraMachine
spec:
  vcpus: 2
  memory: 4Gi          # Kubernetes quantity
  diskSize: 40Gi       # Kubernetes quantity
  image:               # optional; the cluster's baseImage is inherited when omitted
    name: ubuntu-24.04 # resolved by the backend; url + checksum optional
  networks:            # optional; the cluster's networks are inherited when omitted
    - name: br0        # backend network or bridge
  # providerID is written by the controller, not by you
status:
  initialization:
    provisioned: true  # contract: drives Cluster API provisioning orchestration
  addresses:           # surfaced on the Machine once provisioned
    - type: InternalIP
      address: 192.168.15.42
  failureDomain: workstation  # where the backend actually placed it
  conditions: []       # a "Ready" condition mirrors to Machine.InfrastructureReady
```

Applied on its own — with no Cluster API `Machine` to own it — a `HydraMachine`
also needs `hydramachine.infrastructure.cluster.x-k8s.io/standalone: ""`. The
controller will not infer that from a missing owner reference: a machine Cluster
API is about to adopt looks identical until the reference is stamped on, and
provisioning in that window builds a VM with no bootstrap data and the wrong
defaults. `config/samples/` carries a complete, applyable example.

Every spec field is **backend-neutral**. A machine is described by what it must
provide — capacity, an image, network attachments — never by how a particular
backend provides it. There is no libvirt vocabulary in the API and no untyped
escape hatch; backend-specific configuration belongs to the backend. That is what
keeps a future Proxmox or bare-metal backend from being bolted onto an API shaped
around libvirt.

`memory` and `diskSize` are `resource.Quantity` rather than integers-with-units.
That reads naturally (`8Gi`), and it is the same type `corev1.ResourceList` uses,
so the autoscaler capacity contract (PET-27) can reuse these values directly.

#### Pre-drain guest hook

```yaml
spec:
  preDrainHook:
    path: /usr/local/sbin/hydra-pre-drain   # run in the guest, as root, no arguments
    timeoutSeconds: 60                      # optional; default 60, at most 600
```

A machine that sets `preDrainHook` has its Cluster API `Machine` held by the pre-drain hook
`pre-drain.delete.hook.machine.cluster.x-k8s.io/hydra-guest-hook`. When the Machine starts
deleting, the controller runs the program inside the guest (libvirt: through the QEMU guest agent),
waits for it to exit, and releases the hook. Cluster API drains the Node only after that. On a
control-plane machine, that is before KCP removes its etcd member, so the program still runs on a
healthy node. That makes it the place to hand over what the node serves: Hydra's CLI uses it to
move the control-plane virtual IP off a control-plane machine before it is deleted (PET-88).

The hook never blocks a deletion for long.
- **The deletion always goes on.** A program that fails, cannot be run, or is still running after
  `timeoutSeconds` (it is left running, not killed) releases the hook.
- **A hard bound.** An unreachable guest agent or backend is retried on a short timer, but only
  until `timeoutSeconds` plus 60 s after the deletion began.
- **Starts.** A start that failed is retried. A start whose outcome is unknown (a lost reply, a
  controller restart) is not retried, and holds the deletion until `timeoutSeconds`. So the
  program must be idempotent and safe to leave running.
- **Where it doesn't run.** It is not run while the Cluster is being deleted. Where Cluster API
  doesn't wait on pre-drain hooks for other reasons (no Node, the last control-plane machine, a
  control plane being deleted), it may still run, but nothing waits for it.

Deliberately **not** here: GPU. That belongs to the machine-class model in PET-28,
and adding an optional field later is a non-breaking change.

### Immutability

Capacity, image and networks are immutable, enforced by CEL rules in the CRD.
Cluster API's model for changing a machine is to roll it out and replace it, so a
silently-ignored edit becomes an immediate rejection instead. `providerID` is
write-once: absent until the controller sets it, frozen afterwards.

For `image` and `networks` that covers whether they are set at all, not only what
they are set to. Adding one to an existing machine would otherwise be admitted
while changing nothing: the VM was built from whatever the field resolved to at
creation, and the reconciler stops re-reading a machine once its `providerID`
exists — so the object would claim an image the running VM does not have.

`HydraMachineTemplate.spec` is immutable in its entirety — changing a machine
shape means creating a new template and rolling the MachineDeployment onto it,
which keeps a template an accurate record of what its machines were built from.
Setting `providerID` inside a template is rejected outright: it identifies one
machine, and a template describes many.

Its `status` carries the capacity and node platform a machine cloned from it
would have. That is the whole of the contract Cluster Autoscaler needs to scale a
node pool from **zero** replicas, where there is no `Node` left to inspect —
see [docs/scale-from-zero.md](./docs/scale-from-zero.md), which also covers what
the autoscaler will and will not read from a template.

A template is one third of a **node pool** — a group of interchangeable machines
declared by shape and size rather than by name. Hydra adds no node-pool CRD and
no second controller: a pool is a `MachineDeployment`, a `HydraMachineTemplate`
and a `KubeadmConfigTemplate`, and Cluster API already reconciles replica counts,
rolling replacement and autoscaler integration. [docs/node-pools.md](./docs/node-pools.md)
covers which field belongs on which of the three — most of which is not
guessable — and three traps where a field is accepted and then does nothing.

> **Known limitation.** Immutability is enforced with CEL rather than an admission
> webhook. The Cluster API contract asks providers to skip template immutability
> checks during the topology controller's server-side-apply dry runs, which needs
> a webhook to distinguish. Hydra does not use ClusterClass/topology yet — it is
> listed under future enhancements — so CEL is sufficient today. Adopting
> ClusterClass will require revisiting this.

### Validation and defaulting strategy

- **Structural validation** (required fields, min/max, patterns, list keys) comes
  from kubebuilder markers and is enforced by the API server.
- **Cross-field and transition rules** use CEL `XValidation` — image requires
  name or url; immutability; no `providerID` in templates.
- **No defaulting of capacity.** Quietly choosing a machine size for someone is
  worse than making them state it, so `vcpus`, `memory` and `diskSize` are
  required on every machine. `image` and `networks` are optional only because a
  `HydraCluster` can supply them; a machine that resolves to neither is still
  refused — at reconcile time, where the cluster is readable, rather than at
  admission.
- **No admission webhook.** Everything above is declarative, which keeps
  cert-manager out of the install path. Even the `Quantity` comparisons are CEL,
  through its `quantity()` library: memory and disk must exceed zero, and since
  both fields are immutable, a machine admitted with a zero could never be
  corrected afterwards — only deleted.

All of this is tested against a real API server via envtest — CEL rules do not
live in Go, so a unit test on the types would prove nothing. The shipped samples
are applied in the same suite, so schema and samples cannot drift apart.

## Compatibility

| | Version |
|---|---|
| Cluster API | v1.14.0 |
| Cluster API contract | `v1beta2` |
| Go | 1.26 (toolchain go1.26.11) |
| Kubebuilder | v4.15.0 |
| controller-runtime | v0.24.1 |

**Note on imports.** As of Cluster API v1.14 the API types live in a *separate Go module*,
`sigs.k8s.io/cluster-api/api`, and the core package path is
`sigs.k8s.io/cluster-api/api/core/v1beta2`. Older guides referencing
`sigs.k8s.io/cluster-api/api/v1beta1` inside the main module are out of date and will not resolve.

## Local development

Requirements: Go 1.26 (`go.mod` pins `toolchain go1.26.11`, matching the `Dockerfile` and the devcontainer), `make`, Docker (for envtest and image builds). Everything else —
`controller-gen`, `kustomize`, `setup-envtest`, envtest binaries — is downloaded into `bin/` on
first use.

```bash
make generate          # deepcopy / runtime.Object methods
make manifests         # CRDs and RBAC from // +kubebuilder markers
make build             # binary at bin/manager
make test              # unit tests against a real API server via envtest
make lint              # golangci-lint
```

After changing anything under `api/`, run `make generate manifests` — the generated code and CRDs
are committed, so a diff there means you forgot.

`make test` writes a coverage profile to `cover.out`; `go tool cover -html=cover.out` renders it.
CI uploads the same file to Codecov, which is where the coverage badge comes from. What counts
towards it is configured in [`codecov.yml`](./codecov.yml).

### Running the controller against a cluster

```bash
make install                       # apply CRDs to the current kubectl context
make run                           # run the manager locally, outside the cluster
```

`make run` uses your kubeconfig, so the controller runs on your machine while watching the remote
cluster. That is the fastest edit/test loop; no image build, no redeploy.

### Deploying into a cluster

```bash
make docker-build docker-push IMG=<registry>/cluster-api-provider-hydra:tag
make deploy IMG=<registry>/cluster-api-provider-hydra:tag
```

The manager still needs a path to libvirtd, and that is per-host configuration the manifests cannot
guess. [`config/manager/manager.yaml`](./config/manager/manager.yaml) carries the remote and
local-socket variants side by side, including the two settings the local socket also needs — the
hypervisor's `libvirt` gid, and a uid libvirtd can resolve to a host user record. Both were found
by deploying it, and both surface as a connection failure rather than a permission one — which sends
you looking at the socket path or at libvirtd itself.

**Surviving a hypervisor reboot.** Every machine the libvirt backend creates has ACPI, so a host
shutdown can stop its guests cleanly, and is marked to autostart, so libvirtd starts it again when
the host comes back (PET-62). Nothing in the provider needs configuring for that, but two host
settings matter:

- libvirtd must start at boot. Autostart is applied when the daemon starts, so a daemon that is only
  socket-activated starts the machines when the first client connects, not when the host boots.
- `libvirt-guests` decides how guests are stopped at host shutdown. `ON_SHUTDOWN=shutdown` with a
  `SHUTDOWN_TIMEOUT` longer than a guest takes to stop is the clean choice. A guest still running when
  the timeout expires is destroyed.

How long a guest takes to stop is set inside it, by the kubelet's graceful node shutdown. The
example control plane sets `shutdownGracePeriod: 60s` (PET-69), so `SHUTDOWN_TIMEOUT` must be longer
than that plus a margin for the OS: 90s or more. The kubelet only enforces the grace period if
systemd-logind allows a delay lock that long. On Ubuntu, the `unattended-upgrades` package caps
`InhibitDelayMaxSec` at 30s through a logind drop-in that overrides the kubelet's own, so the example
also ships a drop-in that sorts after it. Without that, the kubelet logs `Failed to start node
shutdown manager` and the node shuts down as if no grace period were set. Guests are stopped `PARALLEL_SHUTDOWN` at a time,
so with more guests than that the budget must cover every batch. Without graceful node shutdown the
kubelet does not stop pods in order, and a control-plane machine takes systemd's full 90s stop
timeout: etcd and kube-apiserver are signalled together, and the apiserver, left talking to a dead
etcd, is killed only when the timeout expires.

ACPI applies only to machines defined by a provider that includes it. Machines that already existed
keep their old definition until they are replaced, for example by a rollout. Autostart is set on
every machine this provider creates or finishes creating, so a half-created machine left by an older
version gets autostart but not ACPI: it comes back after a host reboot, but a host shutdown still
destroys it at the timeout.

Two consequences worth knowing. A machine an operator stopped by hand comes back after a host reboot,
because autostart is a property of the domain, not of its last state. And a machine whose autostart
cannot be set is not reported as created: the provider retries until it can be, so a host that refuses
it (an unwritable autostart directory, say) shows up as a machine that never finishes provisioning
rather than as one that silently stays down after the next reboot.

### Installing with clusterctl

Hydra is not in clusterctl's built-in provider list, so name it in a clusterctl config file
(`~/.config/cluster-api/clusterctl.yaml`, or pass `--config`):

```yaml
providers:
  - name: hydra
    type: InfrastructureProvider
    url: https://github.com/Petatron/cluster-api-provider-hydra/releases/latest/infrastructure-components.yaml
```

then:

```bash
clusterctl init --infrastructure hydra            # or hydra:v0.1.0 to pin
```

The provider starts without any site configuration and reports a missing hypervisor only when a
cluster needs one. Give it a hypervisor per cluster (`HydraCluster.spec.hypervisor`, see
[docs/hypervisors.md](docs/hypervisors.md)) or manager-wide through the `libvirt-config` ConfigMap.
Releases are published as described in [docs/releasing.md](docs/releasing.md).

### Building the clusterctl release manifest

```bash
make release-manifests IMG=<registry>/cluster-api-provider-hydra:tag
```

Writes `out/infrastructure-components.yaml` and `out/metadata.yaml` — the two files `clusterctl`
needs to install this provider. `metadata.yaml` declares which Cluster API contract each release
series implements; keep it accurate or `clusterctl` will refuse the provider.

### Moving clusters to another management cluster

`clusterctl move` works for Hydra clusters only when every machine has been
reconciled by a provider that records its identity, and each hypervisor
credentials Secret is labelled to move. [docs/moving.md](docs/moving.md) has the
checklist and the commands that check it. Read it before any move.

## Repository layout

```
api/v1alpha1/          API types (HydraCluster, HydraMachine, HydraMachineTemplate)
cmd/main.go            manager entrypoint; registers both this provider's and CAPI's schemes
internal/controller/   reconcilers
internal/providers/    the backend-neutral MachineProvider interface, and libvirt behind it
internal/cloudinit/    the NoCloud image that carries CABPK bootstrap data into guests
config/                kustomize manifests — CRDs, RBAC, manager Deployment
  └── default/         adds the cluster.x-k8s.io/provider label clusterctl keys off
test/                  envtest and e2e helpers
metadata.yaml          clusterctl contract mapping
```

Backend implementations live under `internal/providers/<backend>/`, behind the `MachineProvider`
interface, so that backend specifics do not leak into the API types. libvirt is the only one so
far; nothing above the interface names it.

## Roadmap

| Issue | Work | Status |
|---|---|---|
| PET-6 | Scaffold | shipped |
| PET-7 | Define the `HydraMachine` / `HydraMachineTemplate` API contracts | shipped |
| PET-8 | Implement the libvirt machine backend and reconciliation | shipped |
| PET-9 | Integrate CABPK bootstrap data, delivered to guests as a NoCloud image | shipped |
| PET-15 | Define `HydraCluster` and the cluster-wide defaults machines inherit | shipped |
| PET-37 | Prove `MachineDeployment` scale-out on real hardware | shipped |
| PET-40 | Let a cluster own its own network, so its endpoint comes from a range Hydra controls | shipped |
| PET-30 | Controller and provisioning-lifecycle metrics | shipped |
| PET-27 | `InfraMachineTemplate` capacity contract for autoscaler scale-from-zero | shipped |
| PET-28 | Define the node-pool and machine-class model | in progress |
| PET-38 | Move the hypervisor connection onto `HydraCluster`, with TLS | planned |

## License

Apache 2.0 — see [LICENSE](./LICENSE).
