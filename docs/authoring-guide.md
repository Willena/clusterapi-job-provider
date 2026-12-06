# Authoring guide: writing recipes

A **recipe** is a `JobTemplate` plus the container image it runs. The controller knows nothing about Ansible, Terraform or CloudBolt: all of that is
in your recipes. Read [contract.md](contract.md) first (variables, volumes, output).

Reference recipes live in `examples/`: `ansible-configure`, `ansible-reset`, `cloudbolt-order`, `cloudbolt-decommission`, `terraform-apply`,
`terraform-destroy`, `fake-infra-order`, `fake-infra-delete`.

> **JobTemplate is not JobMachineTemplate.** A `JobTemplate` is a reusable *Job definition* (what runs). A `JobMachineTemplate` is the CAPI *template of
> `JobMachine` objects* (which steps, which sizing, which params: what MachineDeployment and KCP reference). A step in a `JobMachineTemplate` points to a
> `JobTemplate` with `templateRef`. Mixing them up gives "not found" errors on `templateRef` or on `infrastructureRef`.

## Anatomy

```yaml
apiVersion: infrastructure.cluster.x-k8s.io/v1alpha1
kind: JobTemplate
metadata:
  name: my-order-v1            # immutable: see "Immutability"
spec:
  defaultParams:               # lowest precedence
    poll_timeout_seconds: "2400"
  template:                    # a batchv1 JobTemplateSpec
    spec:
      backoffLimit: 1
      template:
        spec:
          containers:
            - name: order      # the FIRST container is the output container
              image: registry.example.com/capi/cloudbolt:1.0.0
              command: ["/usr/local/bin/cloudbolt-order"]
```

Referenced from a step:

```yaml
create:
  - name: order-vm
    timeout: 45m               # becomes activeDeadlineSeconds: always set it
    templateRef: { name: my-order-v1 }
    params: { blueprint: BP-12 }   # highest precedence
```

Parameters merge as `JobTemplate.defaultParams` < `JobMachineTemplate.spec.template.spec.params` < `step.params`, and arrive as `CAPI_PARAM_<NAME>`.
Document every param of a recipe in comments **and** in `defaultParams` (see the examples).

A step can also carry the Job inline (`job:`) instead of `templateRef` (exactly one of the two), useful for a one-off.

## Idempotency rules (the important part)

A step Job can run **more than once**: `backoffLimit` retries, the retry annotation, a controller restart that re-creates a vanished Job, or a delete that cancels a
create midway. The machine UID is the idempotency key.

1. **Create steps: look up before you create.** "Does a server tagged with `CAPI_MACHINE_UID` exist?" first. If yes, reuse it. Only then order. Store the UID on the
   resource (custom field, tag, description, container label) so the lookup is possible. Never key on the hostname alone (names can be reused across clusters).
2. **Check in-flight work too.** Ordering is asynchronous: a pod killed while polling an order leaves an order that has no server yet. Look for a pending
   order carrying the UID before submitting a new one (the CloudBolt example does).
3. **Never retry a non-idempotent call blindly.** A lost HTTP response on an order submission must not trigger a second submission (the examples retry GETs only).
4. **Delete steps must tolerate partial state**: no VM, a VM still being created, an order half done, state files missing. "Nothing to delete" is **success**.
   Wait for in-flight orders of that UID before concluding there is nothing to delete, or the VM appears after you looked and leaks.
5. **Steps that mutate a host must be re-runnable**: Ansible roles with no side effects on the second run; the bootstrap-data runner skips actions that already
   succeeded (`kubeadm init/join` must never run twice).
6. **Exit non-zero on any failure, zero only when the work is done.** The output is read from the pod that **succeeded**.
7. **Make the result deterministic** across runs: a second run on an existing VM must produce the same `addresses` and `outputs` (the CloudBolt example does, minus
   `orderId` which only the placing run knows).
8. **Don't do kubeadm's job.** No `kubeadm init/join`, certificates or kube-vip placement in a recipe (plan section 2): the bootstrap data from CABPK does it.

## Timeouts

- Set `timeout` on **every** step. It maps to `activeDeadlineSeconds` of the Job, retries included. There is no default.
- Typical values: CloudBolt order 45m, configure 30m (it includes `kubeadm init/join`), decommission 30m, reset 15m.
- Make internal wait loops shorter than the step timeout (`poll_timeout_seconds` < `timeout`) so that the recipe fails with a clear message instead of being
  killed by the deadline.
- `MachineHealthCheck.nodeStartupTimeout` should be larger than the sum of the create steps.

## Outputs

- Write one JSON object to `/dev/termination-log` ([contract.md](contract.md#output)). Use the helper in `examples/images/lib/capi-lib.sh`
  (`capi_build_output`, `capi_emit`): it validates the JSON and enforces the **4 KB** limit.
- Report `addresses` from the order step in the dynamic path: the next step uses them (the examples also expose `address` in `outputs`).
- Report `outputs` (vmId, orderId...) the **delete** steps will need.
- Optionally report `resources` (the size actually provisioned). Large data goes on the PVC.
- Logs go to stdout/stderr, never into the termination message.

## Secrets

- Reference Secrets in the step Job spec (`env.valueFrom.secretKeyRef`, or a `secret` volume). The namespace is the trust boundary; Job pods have no cluster API
  access by default.
- Pool mode: the `JobHost.spec.credentialsRef` Secret is mounted at `/run/capi/host-credentials`. Dynamic mode: mount your own Secret on another path
  (see `vm-credentials` in `ansible-configure`). A `JobTemplate` is static YAML: the Secret name is fixed in the template, publish a new JobTemplate version per Secret.
- Never print secrets: step failures point at the pod, and people read its logs. Do not put secrets in `params` (they are plain spec data and become plain env vars).
- The bootstrap data (`/run/capi/bootstrap/value`) contains join tokens and certificates: do not log it.
- SSH keys from a Secret volume are mode 0644 by default: copy and `chmod 600` before use, as `ansible-configure` does.

## Using the state PVC, and the `clusterctl move` risk

`spec.state: { size: 100Mi }` makes the controller create `<machine>-state` before the first step and mount it at `/run/capi/state` in every step (ReadWriteOnce is
enough: steps are sequential). It is deleted only after the delete steps finish, so a Terraform `destroy` finds its state.

**Risk (plan section 6):** `clusterctl move` does **not** copy PVC data, and losing the management cluster loses the PVCs. A pivot or migration would lose in-flight Terraform state.

Therefore:

- **The lookup by machine UID in CloudBolt (or your infrastructure API) is the source of truth.** The state files are a convenience and a cache.
- A recipe that uses state must cope with it being empty: Terraform recipes import the existing VM by UID before `apply`/`destroy` (see `terraform-apply`,
  `terraform-destroy`) and `terraform-destroy` finally verifies against CloudBolt and decommissions through the API if anything is left.
- Require the PVC explicitly: fail with a clear message if `/run/capi/state` is not mounted rather than silently using ephemeral storage (`capi_state_dir`).
- Prefer not to use state at all when the API lookup is enough (the `cloudbolt-order` recipe only keeps an order id there as a shortcut).
- A default `StorageClass` supporting `ReadWriteOnce` is needed on the management cluster, or set `state.storageClassName`.

## Resource sizing: flavor vs resources

The controller does not interpret sizes; it validates (positive quantities, whole `cpu`), normalizes the units and hands them to the Jobs
(`CAPI_FLAVOR`, `CAPI_RESOURCES_CPU`, `CAPI_RESOURCES_MEMORY_MIB`, `CAPI_RESOURCES_DISK_GIB`, `CAPI_RESOURCES_EXTRA_DISKS`).

- `flavor`: an opaque size name for catalogues with predefined sizes. `resources`: explicit cpu/memory/disk for environments that accept free-form values.
  A dynamic machine must set at least one. If both are set, **both are passed and your recipe decides the precedence: document it.** (`cloudbolt-order`: flavor map
  < explicit resources < `extra_parameters`.)
- `resources` lives in the immutable `JobMachineTemplate.spec.template.spec`: resizing means a new template and a rolling replacement. No in-place resize.
- Pool mode: `resources` is the **minimum capacity** required of a host, `flavor` is ignored for matching and passed through.
- Autoscaling from zero needs `resources` (the controller publishes `status.capacity` and `nodeInfo` of the `JobMachineTemplate` from it). A `flavor` alone gives no capacity.
- A recipe may report the size actually provisioned in the output (`resources`); it is recorded in `JobMachine.status.resources` (useful when CloudBolt rounds to tiers).
- Only the variables for the fields that are set exist: test with `${CAPI_RESOURCES_CPU:-}`.

## Node labels and taints

Two places can say which labels and taints a node gets, and they combine with a fixed priority (highest first):

1. **A capacity annotation you set by hand** on the `MachineDeployment` (`capacity.cluster-autoscaler.kubernetes.io/labels` or `/taints`). The controller never touches it.
2. **The `MachineDeployment` template**: labels with the `node.cluster.x-k8s.io/`, `node-role.kubernetes.io/` or `node-restriction.kubernetes.io/` domain in `spec.template.metadata.labels`, and
   `spec.template.spec.taints`. Cluster API itself applies these to the `Node`.
3. **The `JobMachineTemplate`**: `spec.template.spec.nodeLabels` and `nodeTaints`.

```yaml
kind: JobMachineTemplate
spec:
  template:
    spec:
      resources: { cpu: "8", memory: 32Gi }
      nodeLabels: { workload: batch, example.com/tier: gold }
      nodeTaints:
        - { key: dedicated, value: batch, effect: NoSchedule }
```

What each source does:

- **On the real node**, `nodeLabels` and `nodeTaints` reach the steps as `CAPI_NODE_LABELS` and `CAPI_NODE_TAINTS`. The `ansible-configure` and `fake-infra` recipes put them in `KUBELET_EXTRA_ARGS`
  (`--node-labels`, `--register-with-taints`), so the kubelet registers with them. A recipe of yours must do the same. The `MachineDeployment` labels and taints are applied on top by Cluster API,
  so on the same key the `MachineDeployment` wins here too.
- **For scale-from-zero**, cluster-autoscaler cannot read labels or taints from the infrastructure template, and it reads the labels of a `MachineDeployment` from a path that a `MachineDeployment`
  does not have. The controller therefore writes the **effective** result (template overlaid with the `MachineDeployment`) into the two capacity annotations of every `MachineDeployment` that
  references the template **and** carries both `cluster.x-k8s.io/cluster-api-autoscaler-node-group-{min,max}-size` annotations. Only annotations are written, never the template, so nothing rolls.

Rules of the annotation sync:

- It only manages a field (`labels` or `taints`) when the template defines it. A template without `nodeLabels` and `nodeTaints` changes nothing.
- It records what it wrote in `capj.cluster.x-k8s.io/node-metadata-sync` (`labels=<hash>,taints=<hash>`). If you edit a managed annotation afterwards, the hash no longer matches: the annotation becomes
  yours and is left alone. To hand it back, delete the annotation (and the marker entry).
- Moving the `MachineDeployment` to another template re-syncs it; moving it to a template without labels or taints removes the managed annotations.
- A paused or deleting `MachineDeployment` is skipped.
- A standalone `MachineSet` (without a `MachineDeployment`) is not synced: set the annotations yourself.

Validation (webhook and controller): label keys and values must be valid, taints need a valid key, value and one of `NoSchedule`, `PreferNoSchedule`, `NoExecute`, with no duplicate key and effect.
The kubelet refuses to register with most labels of the `kubernetes.io` and `k8s.io` namespaces (for example `node-role.kubernetes.io/*`), so these are rejected up front instead of failing the join:
put them in the `MachineDeployment` template labels. Control-plane taints belong in `KubeadmControlPlane` (`nodeRegistration.taints`), not here.

## Immutability and versioning

`JobTemplate.spec` is **immutable** (webhook). This keeps the CAPI model: a recipe change must go through a new template and a rollout, otherwise editing a recipe would silently
change what existing `JobMachineTemplate`s do.

Naming convention: **append a version**, `ansible-configure-v1`, `ansible-configure-v2`. To change a recipe:

1. Create `ansible-configure-v2` next to `-v1` (and a new image tag: never reuse a tag, immutability is meaningless if the image behind it moves).
2. Create a new `JobMachineTemplate` pointing at `-v2` (also immutable).
3. Point the `MachineDeployment` / `KubeadmControlPlane` `infrastructureRef` at it: CAPI rolls the machines.
4. Delete `-v1` once nothing references it (machines being deleted still need the delete-step template of their own `JobMachineTemplate`, keep it until they are gone).

The unversioned names in `examples/jobtemplates/` are what the cluster templates reference; for production publish versioned copies and adapt the templates.
Images should be pinned by tag or digest, with `imagePullPolicy: IfNotPresent`.

## Checklist for a new recipe

- [ ] first container is the output container, with a `command`
- [ ] idempotent by machine UID, tolerant of partial state (delete steps especially)
- [ ] every param documented in comments and `defaultParams`; lower-case snake_case keys
- [ ] secrets via `secretKeyRef` or volumes with non-reserved names; no secrets in logs
- [ ] writes a valid JSON of at most 4 KB, `addresses` when the step creates the host
- [ ] sets a step `timeout` in the docs/examples, internal waits shorter than it
- [ ] no `ttlSecondsAfterFinished`, no `CAPI_*` env of your own, no mount on the reserved `/run/capi/{bootstrap,state,host-credentials}` paths
- [ ] tested against the fake-infra flow or a scratch namespace; `bash -n` and shellcheck for shell recipes
