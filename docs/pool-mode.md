# Pool mode

Pool mode brings **pre-provisioned hosts** into a cluster. It is the quick path: no VM to order, so a node joins in the time it takes to run the host-prep
step. It is built in from day one and can be mixed with the dynamic path in the same cluster (for example one `MachineDeployment` each).

There is no `JobHostPool` kind. A pool is a **set of `JobHost` objects selected by label**. Anything can create `JobHost`s: a human, a script, GitOps, or later
a warm-pool job that orders VMs ahead of time.

## 1. Declare the hosts

```yaml
apiVersion: infrastructure.cluster.x-k8s.io/v1alpha1
kind: JobHost
metadata:
  name: host-21
  labels:
    capj.cluster.x-k8s.io/pool: control-plane      # any labels you like, used by hostSelector
spec:
  addresses:
    - { type: InternalIP, address: 10.0.0.21 }
  failureDomain: dc-a
  capacity: { cpu: "8", memory: 32Gi, disk: 200Gi } # optional, see matching below
  vars: { ssh_user: ubuntu }                        # CAPI_HOST_VAR_SSH_USER in the Jobs
  credentialsRef: { name: host-21-ssh }             # mounted at /run/capi/host-credentials
```

The credentials Secret is in the same namespace. The `ansible-configure` and `ansible-reset` recipes expect the keys `ssh-privatekey` (or `id_rsa`), optionally
`password`, `username` and `known_hosts` (when present, host keys are verified):

```sh
kubectl create secret generic host-21-ssh \
  --from-file=ssh-privatekey=$HOME/.ssh/capi_ed25519 \
  --from-literal=username=ubuntu \
  --from-file=known_hosts=./host-21.known_hosts
```

The `status.phase` of a new host is empty, which is treated as `Available` (the JobHost controller sets it).

Hosts must be reachable from the **management cluster network** (that is where the Job pods run), and the user must be able to `sudo` without a password
(or be root).

## 2. Point a template at the pool

```yaml
apiVersion: infrastructure.cluster.x-k8s.io/v1alpha1
kind: JobMachineTemplate
metadata:
  name: demo-control-plane
spec:
  template:
    spec:
      params: { kubernetes_version: "1.31.4" }
      hostSelector:
        matchLabels: { capj.cluster.x-k8s.io/pool: control-plane }
      resources: { cpu: "4", memory: 16Gi }     # MINIMUM capacity of the host (optional)
      create:
        - { name: configure, timeout: 30m, templateRef: { name: ansible-configure } }
      delete:
        - { name: reset, timeout: 15m, templateRef: { name: ansible-reset } }
```

A ready-made template is `templates/cluster-template.yaml` (`clusterctl generate cluster --flavor ...`). `hostSelector` is what makes a machine a pool machine; a machine
without it is dynamic and must set `flavor` or `resources`.

### Variant: power-cycle the hosts between two claims

The template above keeps released hosts **powered on**: `reset` cleans them in place and the next claim is fast. If you want every claim to start from a
clean boot (kernel and runtime state included) and idle hosts to be off, add a power step on each side. This is the same flow as a dynamic machine
(`[order-vm, configure]` / `[decommission]`), with the BMC playing the part of the VM API:

```yaml
      create:
        - { name: power-on,  timeout: 15m, templateRef: { name: host-power-on } }
        - { name: configure, timeout: 30m, templateRef: { name: ansible-configure } }
      delete:
        - { name: reset,     timeout: 15m, templateRef: { name: ansible-reset } }
        - { name: power-off, timeout: 10m, templateRef: { name: host-power-off } }
```

- `host-power-on` powers the host on if needed and waits for its SSH port (`boot_wait_seconds`), so `configure` finds a booted host.
- `host-power-off` asks the OS for a clean shutdown, and cuts the power after `graceful_timeout_seconds`.
- Both are idempotent (they read the power state first) and use Redfish by default (`backend: ipmi` is also available). Other backends (hypervisor API, a
  CloudBolt power action...) are a set of shell functions in `examples/images/host-power/bin/host-power`.
- Each `JobHost` needs its BMC address as a var and the BMC credentials in the same Secret as the SSH key:

  ```yaml
  spec:
    vars: { ssh_user: ubuntu, bmc_address: 10.0.1.21 }   # CAPI_HOST_VAR_BMC_ADDRESS
    credentialsRef: { name: host-21-ssh }                  # keys: ssh-privatekey, bmc-username, bmc-password, optional bmc-ca.crt
  ```
- A host that is **off** when a machine is deleted makes `reset` fail (no SSH) and the host is quarantined. That happens when a claimed host is shut down
  by hand, or when the machine is deleted while `power-on` has not finished (a cancelled create). Recover as in section 5: power the host on, then retry the delete.
- `ansible-reset` is unchanged: it already runs `cloud-init clean`, which pays off here because the next boot runs cloud-init from scratch.

A ready-made template is `templates/cluster-template-pool-power.yaml` (`clusterctl generate cluster --flavor pool-power`).

## 3. Claim flow

1. If a host is already claimed by this machine (`status.claimRef.uid` equals the JobMachine UID) it is reused: the claim is **idempotent after a crash**.
2. Otherwise the controller picks an `Available` host that matches `hostSelector` **and** whose `capacity` satisfies `spec.resources`, and claims it with an
   optimistic-concurrency update (next candidate on conflict).
   - A host with no declared `capacity` only matches machines that set no `resources`. This keeps a "large" worker pool from silently getting a small host.
   - Among candidates, the smallest sufficient capacity (cpu, then memory, then disk) is chosen first, so large hosts stay free for large machines.
   - `flavor` is ignored for matching and passed through to the Jobs.
3. No host free: `HostClaimed=False`, `reason=NoAvailableHost`, requeue every 30s.
4. The create steps run against the host (the first one boots it, with the power-cycle variant): `CAPI_HOST_NAME`, `CAPI_HOST_ADDRESS(ES)`, `CAPI_HOST_VAR_*`, `/run/capi/host-credentials`.
5. `status.addresses` and `status.failureDomain` default from the host. A step output can override them.

```sh
kubectl get jobhosts                   # PHASE and CLAIM columns
kubectl get jobmachines                # HOST column
```

## 4. Release flow

1. On `JobMachine` deletion the host goes `Releasing` and the `delete` steps run (typically `ansible-reset`: `kubeadm reset`, remove Kubernetes state, CNI interfaces,
   iptables rules and the identity files), then optionally `host-power-off` (see the power-cycle variant above).
2. Success: the host is `Available` again and can be claimed by the next machine.
3. Failure: the host is **`Quarantined`**: never silently reused, `status.message` has the reason, and the machine stays in deletion with `Ready=False/StepFailed`.

Reset requirements (a host is reused, so the reset is part of the contract of your recipe): it must leave no Kubernetes state, no stale kubelet identity, no provider-id file,
no leftover containers, and must not need the old machine's data. `examples/ansible/reset.yml` is a starting point; extend it with whatever your hardening or
agents install.

## 5. Quarantine and recovery

A host is quarantined when its delete steps fail, or when it is `Claimed`/`Releasing` but the claiming JobMachine no longer exists (manual cleanup needed).
Quarantined hosts are left alone by every controller. The procedure to bring one back is in
[contract.md, "How a human un-quarantines a host"](contract.md#how-a-human-un-quarantines-a-host):

1. find the cause (`status.message`, the logs of the failed delete Job's pod);
2. fix the host;
3. let the old JobMachine finish deleting (bump the `infrastructure.cluster.x-k8s.io/retry` annotation, or remove its finalizer if the host is already clean);
4. put it back:
   ```sh
   kubectl patch jobhost host-21 --subresource=status --type=merge -p '{"status":{"phase":"Available","message":""}}'
   ```

To retire a host permanently, delete the `JobHost` once it is not claimed. (The `jobhost.infrastructure.cluster.x-k8s.io` finalizer constant exists in the API but the controller does not add it yet: nothing stops you deleting a claimed host, so check `status.phase` first.)

## 6. Operational notes

- **Capacity planning:** keep at least one spare host per `hostSelector` for rolling updates: a KCP or MachineDeployment rollout creates the replacement machine before
  deleting the old one (surge), so it needs a free host.
- **Failure domains:** set `failureDomain` on hosts to have it copied to `JobMachine.status.failureDomain`.
- **Mixing:** one `MachineDeployment` can use the pool (`hostSelector` + `[configure]`) and another the dynamic path (`[order-vm, configure]`). Label hosts per pool.
- **Scale from zero:** needs explicit `resources` on the template; with `hostSelector` they double as the minimum host capacity.
- **Kubelet identity:** the `configure` step sets the hostname to `$CAPI_MACHINE_NAME` and the kubelet `--provider-id=$CAPI_PROVIDER_ID` (`node-identity` role),
  and `reset` removes both. Do not set a hostname in the host image that the Node name depends on.
- **Hosts not managed by this provider after release:** the reset leaves packages and OS preparation in place on purpose, so the next claim is fast.
  Without the power-cycle variant the host also stays powered on, and nothing reboots it.
