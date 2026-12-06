# Controller-to-Job contract

This is what the controller guarantees to a step Job, and what it expects back. It is the only interface between the
Go controller and your recipes (Ansible, Terraform, CloudBolt, anything). Source of truth: plan section 5 and
`internal/engine`.

Contents: [Naming](#naming) · [Environment](#environment-variables) · [Volumes](#volumes) · [Output](#output) ·
[Rules enforced on Jobs](#rules-enforced-on-jobs) · [Ordering](#ordering-and-lifecycle) ·
[Failure and retry](#failure-handling-and-retry) · [Pause](#pause) · [Deletion](#deletion-semantics) ·
[JobHost lifecycle](#jobhost-lifecycle)

## Naming

| Object | Name |
|---|---|
| Step Job | `<owner>-<create\|delete>-<step>`, owned by the `JobMachine` (or `JobCluster`). Longer than 63 characters: truncated and suffixed with a short hash. |
| State PVC | `<owner>-state` |
| Labels on Jobs, their Pods and the PVC | `infrastructure.cluster.x-k8s.io/job-machine-name` (or `job-cluster-name`), `infrastructure.cluster.x-k8s.io/step-stage` (`create`/`delete`), `infrastructure.cluster.x-k8s.io/step-name` (Jobs only) |
| Provider ID | `job://<namespace>/<machine-name>`, unless a step outputs `providerID` |
| Finalizers | `jobmachine.infrastructure.cluster.x-k8s.io`, `jobcluster.infrastructure.cluster.x-k8s.io`, `jobhost.infrastructure.cluster.x-k8s.io` (declared in the API, not added by the controller yet) |

Step names are DNS labels of at most 40 characters. They appear in Job names and in output variable names.

## Environment variables

Injected into **every container and every initContainer** of every step Job, before the variables of the
JobTemplate. Values reach the container verbatim (`$` is escaped), so a param value is never expanded by Kubernetes. Because
the contract variables come first, your own `env` entries and `command`/`args` can reference them with
`$(CAPI_MACHINE_NAME)`: no templating engine is needed.

**Naming rule** for every `<NAME>`, `<KEY>` and `<STEP>` below: upper-case the string and replace every character
outside `[A-Z0-9_]` with `_`. So the param `cloudbolt-group` is `CAPI_PARAM_CLOUDBOLT_GROUP`, the param `cloudboltGroup` is
`CAPI_PARAM_CLOUDBOLTGROUP` (camelCase boundaries are **not** split) and the output `vmId` of step `order-vm` is
`CAPI_OUTPUT_ORDER_VM_VMID`. Prefer lower-case snake_case keys. (The example recipes also accept the
camelCase spelling of a snake_case key: `capi_param kubernetes_version` finds `kubernetesVersion`.)

| Variable | Meaning | Set |
|---|---|---|
| `CAPI_CLUSTER_NAME` | name of the `Cluster` | JobMachine steps |
| `CAPI_MACHINE_NAME` | name of the owner `Machine` | JobMachine steps |
| `CAPI_MACHINE_UID` | UID of the owner `Machine`: **the idempotency key** | JobMachine steps |
| `CAPI_NAMESPACE` | namespace | always |
| `CAPI_ROLE` | `control-plane` (Machine carries the `cluster.x-k8s.io/control-plane` label) or `worker` | JobMachine steps |
| `CAPI_PROVIDER_ID` | `job://<namespace>/<machine-name>`, or the `providerID` a previous step output | JobMachine steps |
| `CAPI_FAILURE_DOMAIN` | `Machine.spec.failureDomain`, else the host's failure domain (pool) | when not empty |
| `CAPI_PARAM_<NAME>` | merged params, precedence `JobTemplate.defaultParams` < owner `spec.params` < `step.params` | one per param |
| `CAPI_FLAVOR` | the opaque `flavor` | when set |
| `CAPI_RESOURCES_CPU` | vCPU count (integer) | when `resources.cpu` set |
| `CAPI_RESOURCES_MEMORY_MIB` | memory in MiB, rounded up | when `resources.memory` set |
| `CAPI_RESOURCES_DISK_GIB` | root disk in GiB, rounded up | when `resources.disk` set |
| `CAPI_RESOURCES_EXTRA_DISKS` | JSON array, e.g. `[{"name":"etcd","sizeGiB":50,"params":{}}]` | when `resources.extraDisks` set |
| `CAPI_NODE_LABELS` | `nodeLabels` as `k=v,k=v`, sorted: the format of `kubelet --node-labels` | when `nodeLabels` set |
| `CAPI_NODE_TAINTS` | `nodeTaints` as `k=v:Effect,k=v:Effect`, sorted, `k=:Effect` for an empty value: the format of `kubelet --register-with-taints` | when `nodeTaints` set |
| `CAPI_OUTPUT_<STEP>_<KEY>` | outputs of **earlier** steps (create outputs are kept for the delete steps) | after the step succeeded |
| `CAPI_HOST_NAME` | `JobHost` name | pool mode |
| `CAPI_HOST_ADDRESS` | first `InternalIP` of the host, else its first address | pool mode |
| `CAPI_HOST_ADDRESSES` | JSON array of `{"type","address"}` | pool mode |
| `CAPI_HOST_VAR_<KEY>` | one per `JobHost.spec.vars` entry | pool mode |

Sizing variables are only set for the fields that are specified; units are normalized, a recipe never parses `8Gi`.
A recipe may ignore any variable it does not need. For a `JobCluster` the machine variables (`CAPI_MACHINE_*`,
`CAPI_ROLE`, `CAPI_PROVIDER_ID`) are not set.

## Volumes

| Path | Content | Mounted |
|---|---|---|
| `/run/capi/bootstrap/value` | the bootstrap data (CABPK cloud-config), plain text | JobMachine **create** steps, read-only; volume `capi-bootstrap`. Not mounted in delete steps: CAPI deletes the Secret together with the Machine |
| `/run/capi/bootstrap/format` | `cloud-config` or `ignition` | same |
| `/run/capi/host-credentials/` | the keys of `JobHost.spec.credentialsRef` Secret | pool mode, read-only; volume `capi-host-credentials` |
| `/run/capi/state/` | the per-machine PVC (`<machine>-state`) | when `spec.state` is set; volume `capi-state` |

The three volume names above are reserved: a volume or mount of the JobTemplate with the same name is replaced. Use other
names (and other paths) for your own Secrets, for example `vm-credentials` at `/run/capi/vm-credentials` in the
`ansible-configure` example.

## Output

A step reports back by writing a JSON object to the **termination message** of its output container: the first container,
or `step.outputContainer`. Write it to `/dev/termination-log` (the default `terminationMessagePath`). The controller reads it from
the pod that succeeded. An empty message is valid (no output).

```json
{
  "providerID": "optional override of job://<ns>/<machine>",
  "addresses": [{"type": "InternalIP", "address": "10.1.2.3"}],
  "failureDomain": "dc-a",
  "resources": {"cpu": "4", "memory": "16Gi", "disk": "80Gi"},
  "outputs": {"vmId": "1234", "orderId": "99"}
}
```

| Field | Effect |
|---|---|
| `addresses` | replaces `JobMachine.status.addresses` (pool mode defaults them from the `JobHost`). Types: `InternalIP`, `ExternalIP`, `InternalDNS`, `ExternalDNS`, `Hostname`. |
| `providerID` | replaces `spec.providerID`; later steps get it in `CAPI_PROVIDER_ID`. Make sure the kubelet is started with the same `--provider-id`. |
| `failureDomain` | sets `status.failureDomain` |
| `resources` | observed size, recorded in `status.resources` (quantities as strings) |
| `outputs` | `string -> string`; stored in `status.outputs[<step>]` and exposed to **later steps** (create and delete) as `CAPI_OUTPUT_<STEP>_<KEY>` |

Limits and traps:

- A termination message is at most **4096 bytes** (Kubernetes truncates beyond that, which makes the JSON invalid and the step fail). Put
  large data on the state PVC.
- Invalid JSON fails the step (`Job ... container "...": invalid step output`).
- Only `outputs` are visible to later steps. Output values are strings.
- For a `JobCluster` the reserved keys are `controlPlaneEndpoint` (`{"host","port"}`) and `failureDomains`.
- Only the output of the **succeeded** Job is read. A script that writes the message and then fails produces nothing.

## Rules enforced on Jobs

- `restartPolicy` is forced to `Never`. Retries are Job-level (`backoffLimit`, default **2** when the template does not set one), so a
  recipe can run more than once: it **must be idempotent**.
- `ttlSecondsAfterFinished` is forbidden by the webhook and dropped by the engine. Step success is recorded in
  `status.steps`, never inferred from the existence of a Job: a garbage-collected Job must not be re-run (it would order a second VM).
- `step.timeout` maps to the Job's `activeDeadlineSeconds` (it covers all retries of the Job).
- `automountServiceAccountToken` is `false` unless the template sets a service account: Job pods have no cluster API access by default.
- The Job `selector` and `manualSelector` of a template are cleared. The Job is owned by the `JobMachine` (controller reference), so it
  is garbage-collected with it.
- Steps run **strictly in order**: step N+1 is created only after step N is recorded `Succeeded`.

## Ordering and lifecycle

`JobMachine` create path (plan section 3):

1. Find the owner `Machine` and `Cluster`; wait if either is missing (`Ready=False`, `WaitingForOwner`). The finalizer is added once both exist.
2. Wait for `Cluster.status.initialization.infrastructureProvisioned` (`WaitingForClusterInfrastructure`). This never blocks deletion.
3. Wait for `Machine.spec.bootstrap.dataSecretName` (`WaitingForBootstrapData`).
4. Pool mode: claim a `JobHost` (`HostClaimed`; `NoAvailableHost` while none is free).
5. If `spec.state` is set: create the PVC (`StateReady`).
6. Persist `spec.providerID` (`job://...`) so every step sees the same `CAPI_PROVIDER_ID`.
7. Run the `create` steps in order. Outputs are applied as each step completes.
8. When all succeeded: `status.initialization.provisioned=true`, `Ready=True` (`StepsSucceeded`). `provisioned` never goes back to false.

Conditions on `JobMachine`: `Ready`, `Paused`, `HostClaimed`, `StateReady`, `StepsCompleted` (reasons in `api/v1alpha1/conditions.go`).
`JobCluster` has `Ready`, `Paused`, `StepsCompleted`, `StateReady`.

## Failure handling and retry

- A Job that fails (after `backoffLimit`, or `activeDeadlineSeconds` reached), or whose output is invalid, marks the step `Failed`.
  `Ready=False`, `reason=StepFailed`, and the message names the step, the Job and the Pod (`step "order-vm" failed (job m-1-create-order-vm, pod ...)`).
  There are no terminal failures in v1beta2: the object stays as it is and nothing is retried by itself.
- Recovery, any of:
  - **Retry annotation**: set `infrastructure.cluster.x-k8s.io/retry` to any **new** value on the `JobMachine` (or `JobCluster`):
    ```sh
    kubectl annotate jobmachine <name> infrastructure.cluster.x-k8s.io/retry="$(date +%s)" --overwrite
    ```
    The controller compares it with `status.lastRetry`; when different, the failed steps of the active stage (create, or delete while deleting) are reset and
    their Jobs deleted and recreated. Succeeded steps are not re-run.
  - Let `MachineHealthCheck` replace the Machine (`nodeStartupTimeout`).
- A `Failed` step stays `Failed`: deleting its Job does not restart it, only the retry annotation does. A step recorded `Running` whose Job
  disappeared is created again (success is only ever read from the status).

## Pause

`Cluster.spec.paused` or the `cluster.x-k8s.io/paused` annotation on the object: the controller does not reconcile, **deletion included**,
and sets the `Paused` condition. Jobs that are already running are not touched.

## Deletion semantics

On `JobMachine` deletion, in order:

1. If the create stage is not finished, the running create Job is cancelled (deleted). Finished Jobs stay.
2. Pool mode: the host goes `Releasing`.
3. The `delete` steps run in order. They receive the outputs of the create steps (`CAPI_OUTPUT_...`) and, in pool mode, the host variables
   and credentials. They **must be idempotent** and tolerate partial state (a half-completed order, a missing VM): a create may have been cancelled midway.
   `continueOnFailure: true` (delete steps only) lets later steps run after a failure.
4. Success: pool host released (`Available`; or `Quarantined` if a `continueOnFailure` step failed), state PVC deleted, finalizer removed.
5. Failure: `Ready=False/StepFailed` and the JobMachine stays in deletion until a retry succeeds or a human removes the finalizer. In pool mode the host is
   **quarantined** immediately (see below).

The state PVC is deleted only after the delete steps, so `terraform destroy` finds its state.

## JobHost lifecycle

```mermaid
stateDiagram-v2
    [*] --> Available: JobHost created (empty phase = Available)
    Available --> Claimed: JobMachine claims it (optimistic update)
    Claimed --> Releasing: JobMachine deleted, delete steps start
    Releasing --> Available: delete steps succeeded
    Releasing --> Quarantined: delete step failed
    Claimed --> Quarantined: claiming JobMachine disappeared
    Quarantined --> Available: a human fixes the host and patches the status
```

- A claim is `status.claimRef` (`name`, `uid` of the JobMachine). The claim is idempotent after a crash (the host already claimed by this machine is found first).
- **Quarantined hosts are never claimed again.** The reason is in `status.message`.
- The JobHost controller also quarantines a `Claimed`/`Releasing` host whose JobMachine no longer exists ("manual cleanup required").

### How a human un-quarantines a host

1. Look at why: `kubectl get jobhost <h> -o jsonpath='{.status.message}'`, then the logs of the failed `...-delete-...` Job's pod.
2. Fix the host (run the reset by hand, reinstall...).
3. If the old `JobMachine` is still in deletion, let it finish **first** (bump the retry annotation so the delete steps re-run, or remove its
   finalizer if the host is already clean). Otherwise the host could be claimed by a new machine while the old reset still runs against it.
4. Put the host back in the pool. The phase is in the status subresource:
   ```sh
   kubectl patch jobhost <h> --subresource=status --type=merge -p '{"status":{"phase":"Available","message":""}}'
   ```
   (`kubectl` 1.24 or later for `--subresource`.)
