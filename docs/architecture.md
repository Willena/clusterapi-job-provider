# Architecture

`clusterapi-job-provider` is a generic Cluster API **infrastructure provider** (contract **v1beta2**, API group `infrastructure.cluster.x-k8s.io`, version
`v1alpha1`). It creates or claims hosts, prepares them and delivers the bootstrap data by running **user-defined Kubernetes Jobs** at the right points of
the CAPI lifecycle. Nothing about Ansible, Terraform or CloudBolt is in the Go controller: it is all in the Job images and manifests.
The decision record is [plan/clusterapi-job-provider.md](../plan/clusterapi-job-provider.md).

## Responsibility split

| Concern | Owner |
|---|---|
| Host creation or claim, OS preparation, bootstrap data delivery, host deletion or release | **this provider**, through Jobs |
| `kubeadm init/join`, certificates, kubelet config, kube-vip static pod | CABPK + KCP (bootstrap data, `KubeadmControlPlane.spec.kubeadmConfigSpec.files`) |
| Control-plane lifecycle and upgrades | KCP |
| Scaling and rolling updates | CAPI core (`MachineDeployment`) |
| Node health and remediation | `MachineHealthCheck` |

The controller never runs `kubeadm`. The control-plane endpoint is a user-supplied VIP (kube-vip static pod, placed by the KCP `files`).

## Kinds

| Kind | Role |
|---|---|
| `JobCluster`, `JobClusterTemplate` | endpoint, failure domains, optional cluster-level steps (for example an IPAM reservation) |
| `JobMachine`, `JobMachineTemplate` | create and delete step lists, params, sizing (flavor and resources), host selector and state PVC |
| `JobTemplate` | reusable, **immutable** Job definition referenced from steps |
| `JobHost` | one pre-provisioned host of the pool |

```mermaid
flowchart LR
  subgraph CAPI["Cluster API core + CABPK + KCP"]
    M[Machine] --> BS[(bootstrap Secret)]
    C[Cluster] --> JC
    M --> JM
  end
  subgraph P["this provider"]
    JC[JobCluster]
    JM[JobMachine]
    JMT[JobMachineTemplate] -. cloned into .-> JM
    JT[JobTemplate] -. templateRef .-> JM
    JH[JobHost pool] -. claim .-> JM
    JM -- creates --> J[step Jobs]
    JM -- creates --> PVC[(state PVC)]
  end
  J -- reads --> BS
  J -- "mounts/reads" --> PVC
  J -- "SSH / API / Terraform" --> INFRA[(hosts / CloudBolt)]
```

## Code layout

```
api/v1alpha1/            types, conditions, validation markers
internal/controller/     jobcluster, jobmachine, jobhost, jobmachinetemplate reconcilers
internal/engine/         step runner: Job build, env injection, output parsing, state PVC. No CAPI coupling beyond the env/output contract
internal/pool/           claim and release of JobHosts
internal/webhooks/       template immutability (SSA dry-run aware), step validation
config/                  CRDs, RBAC, manager, webhooks, cert-manager
templates/               clusterctl cluster templates (pool and dynamic)
examples/                JobTemplates, recipe images, host-prep playbooks, fake-infra
```

The `engine` only creates, reads and deletes Jobs and PVCs and returns new step statuses; the controllers patch the owner. This keeps the `JobCluster` and
`JobMachine` controllers thin.

## JobMachine reconcile flow

```mermaid
flowchart TD
  A([reconcile]) --> B{owner Machine and<br/>Cluster found?}
  B -- no --> B1[Ready=False WaitingForOwner]
  B -- yes --> F[ensure finalizer]
  F --> P{paused?}
  P -- yes --> P1[Paused condition, stop<br/>deletion included]
  P -- no --> D{deletionTimestamp?}
  D -- yes --> DEL([delete flow])
  D -- no --> PR{already provisioned?}
  PR -- yes --> R1[Ready=True]
  PR -- no --> I{Cluster infrastructure<br/>provisioned?}
  I -- no --> I1[Ready=False WaitingForClusterInfrastructure]
  I -- yes --> BD{bootstrap data<br/>secret set?}
  BD -- no --> BD1[Ready=False WaitingForBootstrapData]
  BD -- yes --> H{hostSelector?}
  H -- yes --> CL[claim JobHost]
  CL -- none free --> CL1[HostClaimed=False NoAvailableHost, requeue 30s]
  CL -- claimed --> S
  H -- no --> S{spec.state?}
  S -- yes --> PVC[ensure PVC] --> ID
  S -- no --> ID[persist spec.providerID]
  ID --> ST[run create steps in order]
  ST -- Job running --> ST1[Ready=False StepRunning, requeue]
  ST -- step Failed --> ST2[Ready=False StepFailed]
  ST -- all Succeeded --> OK[apply outputs: providerID, addresses<br/>initialization.provisioned=true<br/>Ready=True]
```

Every pass ends with a patch of spec (providerID) and status; `spec.providerID` is patched before `status.initialization.provisioned`.

## Step execution

```mermaid
sequenceDiagram
  participant C as JobMachine controller
  participant E as engine.Runner
  participant K as Kubernetes (Jobs, Pods)
  C->>E: Reconcile(stage, steps, statuses, outputs)
  E->>E: build Job: merge params, inject CAPI_* env, volumes, restartPolicy=Never
  E->>K: create Job <machine>-create-<step> (owned by JobMachine)
  K-->>E: Job Complete / Failed (watch)
  E->>K: read termination message of the output container
  E-->>C: new step statuses + parsed output
  C->>C: apply outputs (providerID, addresses, status.outputs), patch
  Note over C,E: step N+1 is created only after step N is recorded Succeeded
```

Success is recorded in `status.steps`, never inferred from the existence of a Job, so garbage collection of a Job cannot cause a re-run.

## Delete flow

```mermaid
flowchart TD
  X([deletionTimestamp]) --> C1{create stage<br/>unfinished?}
  C1 -- yes --> C2[cancel running create Jobs]
  C1 -- no --> M
  C2 --> M{pool machine?}
  M -- yes --> M1[host -> Releasing]
  M -- no --> S
  M1 --> S[run delete steps in order<br/>idempotent, tolerate partial state]
  S -- running --> S1[Ready=False Deleting, requeue]
  S -- failed --> F{pool?}
  F -- yes --> F1[host -> Quarantined]
  F -- no --> F2
  F1 --> F2[Ready=False StepFailed<br/>stay in deletion until retry annotation<br/>or a human removes the finalizer]
  S -- done --> R{pool?}
  R -- yes --> R1[host -> Available<br/>or Quarantined if a continueOnFailure step failed]
  R -- no --> R2
  R1 --> R2[delete state PVC] --> R3[remove finalizer]
```

Deletion never waits for `Cluster.status.initialization.infrastructureProvisioned` or for the bootstrap data.

## JobCluster

Smaller: no host, no bootstrap data. It copies `spec.controlPlaneEndpoint` and `spec.failureDomains` to the status, can run optional create/delete steps (for example an IPAM
reservation whose output `controlPlaneEndpoint` or `failureDomains` is applied), and sets `status.initialization.provisioned`. Objects labelled `cluster.x-k8s.io/managed-by` are skipped.

## Pool and dynamic paths side by side

```mermaid
flowchart LR
  subgraph Dynamic
    O[order-vm<br/>cloudbolt-order] --> CF1[configure<br/>ansible-configure]
    CF1 -. delete .-> DC[decommission<br/>cloudbolt-decommission]
  end
  subgraph Pool
    CL[claim JobHost] --> CF2[configure<br/>ansible-configure]
    CF2 -. delete .-> RS[reset<br/>ansible-reset]
  end
  subgraph Pool with power cycle
    CL3[claim JobHost] --> PO[power-on<br/>host-power-on] --> CF3[configure<br/>ansible-configure]
    CF3 -. delete .-> RS3[reset<br/>ansible-reset] -.-> PF[power-off<br/>host-power-off]
  end
  CF1 --> BS[bootstrap data runs kubeadm join]
  CF2 --> BS
  CF3 --> BS
```

## Security model

- Job pods get **no cluster API access** by default (`automountServiceAccountToken: false`).
- Secrets (CloudBolt token, SSH keys) are referenced in the step Job spec. The **namespace is the trust boundary**: whoever can create a `JobTemplate` or an inline step can run a
  container with the Secrets of that namespace. Restrict RBAC on these kinds accordingly.
- The `fake-infra` recipe mounts the host Docker socket: CI only.
- The bootstrap Secret (join tokens, certificates) is mounted read-only in the create step pods of the machine it belongs to (not in delete steps).
