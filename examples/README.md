# Reference recipes

Everything here is **recipe code**: JobTemplates, the images they run, and the host-prep playbooks. The Go controller knows none of it.
Read [docs/contract.md](../docs/contract.md) and [docs/authoring-guide.md](../docs/authoring-guide.md) before adapting them.

| Path | What |
|---|---|
| `jobtemplates/` | `ansible-configure`, `ansible-reset`, `host-power-on`, `host-power-off`, `cloudbolt-order`, `cloudbolt-decommission`, `terraform-apply`, `terraform-destroy`, `fake-infra-order`, `fake-infra-delete`. Params documented in each file's header and `defaultParams`. |
| `images/ansible-configure/` | image of `ansible-configure` and `ansible-reset` (based on `quay.io/ansible/ansible-runner`) |
| `images/host-power/` | image of `host-power-on` / `host-power-off`: power a pool host on or off through its BMC (Redfish, IPMI; bash, curl, jq, ipmitool) |
| `images/cloudbolt/` | image of `cloudbolt-order` and `cloudbolt-decommission` (bash, curl, jq; CloudBolt REST API) |
| `images/terraform/` | image of `terraform-apply` and `terraform-destroy` (Terraform + a skeleton CloudBolt module) |
| `images/fake-infra/` | image of `fake-infra-order` / `fake-infra-delete`: a kind node container as a "VM" (CI only) |
| `images/lib/` | shared helpers: `capi-lib.sh` (params, outputs, termination message), `cb-lib.sh` (CloudBolt API), `cloud-config-to-sh.py` |
| `images/selftest/` | smoke test of the shell recipes against a fake CloudBolt (`make examples-test`) |
| `ansible/` | host-prep playbook skeleton: roles `os-prep`, `containerd`, `kubelet-kubeadm-packages`, `node-identity`, `bootstrap-data`; **no** kubeadm init/join, certificates or kube-vip. See its README on splitting existing playbooks. |

## Using them

```sh
make examples-images                     # builds <registry>/{ansible-configure,host-power,cloudbolt,terraform,fake-infra}:dev
# push them to your registry and edit the image references in the JobTemplates, then:
kubectl apply -n <namespace> -f examples/jobtemplates/ansible-configure.yaml -f examples/jobtemplates/ansible-reset.yaml    # pool
kubectl apply -n <namespace> -f examples/jobtemplates/host-power-on.yaml -f examples/jobtemplates/host-power-off.yaml       # pool, power-cycled hosts (in addition)
kubectl apply -n <namespace> -f examples/jobtemplates/cloudbolt-order.yaml -f examples/jobtemplates/cloudbolt-decommission.yaml   # dynamic (REST)
```

The image names default to `ghcr.io/willena/clusterapi-job-provider/examples/<image>:dev` (`EXAMPLES_REGISTRY`, `EXAMPLES_TAG`). Build context is `examples/`.

**Versioning:** `JobTemplate.spec` is immutable. The files here use the unversioned names the cluster templates reference. For real use publish
`<name>-v1`, `<name>-v2`... with pinned image tags and roll machines by pointing a new `JobMachineTemplate` at the new version.

## Caveats

- `cloudbolt-*` and `terraform-*` follow the CloudBolt v2 REST API and a placeholder Terraform provider schema; they were exercised against a fake CloudBolt only. Endpoint
  paths, blueprint/build-item parameter names and approval flows differ between installations: everything environment-specific is a param. Validate against your CloudBolt first.
- The Ansible roles were not run in the authoring environment (no Ansible, no target host). Treat them as a skeleton to fork.
- `host-power-*` was exercised against shims of a Redfish BMC and of `ipmitool` only (`make examples-test`). Redfish vendors differ (system path, supported
  `ResetType`s, TLS): check against your BMCs, using `redfish_system` and `bmc_insecure` if needed.
- `fake-infra-*` mounts the Docker socket of the node: throw-away CI clusters only.
