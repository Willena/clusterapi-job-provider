# Host-preparation playbooks

Skeleton of the playbooks run by the `ansible-configure` and `ansible-reset` recipes
(`examples/images/ansible-configure`). They are meant to be **forked and adapted** to your OS images.

| Playbook | Used by | Purpose |
|---|---|---|
| `site.yml` | `ansible-configure` | roles `os-prep`, `containerd`, `kubelet-kubeadm-packages`, `node-identity`, `bootstrap-data` |
| `reset.yml` | `ansible-reset` | undo kubeadm and the node identity so that a pool host can be reused |

## Roles

| Role | What it does | Variables |
|---|---|---|
| `os-prep` | swap off, `overlay` and `br_netfilter` modules, sysctls (`ip_forward`, bridge netfilter) | `os_prep_extra_sysctls` |
| `containerd` | installs containerd, writes a config with `SystemdCgroup = true` | `containerd_manage` (default `true`), `containerd_package` |
| `kubelet-kubeadm-packages` | installs `kubelet`, `kubeadm`, `kubectl` from pkgs.k8s.io, pinned and held, kubelet enabled but **not started** | `kubernetes_version` (empty = packages are baked in the image, only checked) |
| `node-identity` | hostname = `capi_machine_name`; `KUBELET_EXTRA_ARGS=--provider-id=<capi_provider_id>` plus `--node-labels` and `--register-with-taints` when set, in `/etc/default/kubelet` (Debian) or `/etc/sysconfig/kubelet` (RHEL) | `node_labels` (from `CAPI_NODE_LABELS`), `node_taints` (from `CAPI_NODE_TAINTS`), `kubelet_extra_args` |
| `bootstrap-data` | delivers `/run/capi/bootstrap/value` (cloud-config from CABPK) to the host and runs it | `bootstrap_method`: `runner` (default), `cloud-init`, `none` |

The kubelet needs `--provider-id=$CAPI_PROVIDER_ID` so that the `Node` gets the same provider ID as the
`JobMachine`. kubeadm does not overwrite `/etc/default/kubelet` or `/etc/sysconfig/kubelet`, so the flag survives
`kubeadm init/join`.

## What is NOT here, on purpose

The provider only creates or claims the host, prepares the OS and delivers the bootstrap data
(plan section 2). These belong to Cluster API and must **not** be in these playbooks:

- `kubeadm init` / `kubeadm join` (CABPK generates them into the bootstrap data, KCP orders them)
- control-plane certificates, `kubeadm` config files, etcd configuration
- kube-vip static pod manifest (set it in `KubeadmControlPlane.spec.kubeadmConfigSpec.files`; for kubeadm >= 1.29 add the
  `super-admin.conf` workaround in `preKubeadmCommands` / `postKubeadmCommands`)
- CNI, CCM, CSI installation

## Splitting an existing playbook

1. **Classify every task** of your current "build a cluster" playbooks:
   - OS and runtime preparation (packages, sysctl, swap, modules, container runtime, kubelet/kubeadm/kubectl install,
     users, NTP, certificates of your corporate CA, hardening) -> keep, move into roles under `roles/`.
   - `kubeadm init`, `kubeadm join`, token or certificate-key handling, `kubeadm config`, copying `admin.conf`,
     kube-vip manifests, CNI manifests -> **drop**. Express them in the CABPK objects instead:
     `KubeadmControlPlane.spec.kubeadmConfigSpec` (`clusterConfiguration`, `initConfiguration`, `joinConfiguration`,
     `files`, `preKubeadmCommands`, `postKubeadmCommands`) and `KubeadmConfigTemplate` for workers.
2. **Make the roles host-local and idempotent.** A step Job is retried (`backoffLimit`) and re-run after failures: running
   the roles twice must be a no-op. No inventory groups, no cross-host facts (a Job only sees one host).
3. **Drop inventory coupling.** The recipe generates a one-host inventory (`<address>,`). Replace `groups['masters']`,
   `hostvars[...]` and similar by variables passed with `-e` (see the `capi_*` variables in `site.yml`).
4. **Parametrize with variables**, not with files per cluster: `kubernetes_version`, proxies, registries, NTP servers
   are passed as `CAPI_PARAM_*` params on the `JobMachineTemplate` and reach the playbook through the `extra_vars_json` param.
5. **Move per-machine identity to `node-identity`**: hostname and provider-id must come from `capi_machine_name`
   and `capi_provider_id`, never from the inventory.
6. **Write the matching `reset.yml`** for pool hosts: everything the bootstrap data and the roles changed on the host
   and that would prevent a reuse. A host that cannot be reset is quarantined, never silently reused.
7. **Test with the fake-infra recipe**, then on one pool host, before rolling out.

To use your own playbooks, copy them into `examples/ansible/` (they are baked in the image at `/opt/capi/ansible`) or build
a derived image `FROM` the example image and `COPY` them, then set the `playbook` param.
