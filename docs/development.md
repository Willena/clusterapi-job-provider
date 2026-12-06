# Development

## Prerequisites

Go (see `go.mod`), Docker, `kubectl` (it bundles kustomize; `KUSTOMIZE="kustomize build"` uses a standalone binary), `kind`, `clusterctl`, `jq`. `bin/controller-gen` and
`bin/setup-envtest` are not committed: `make tools` installs them (`make generate` / `make manifests` install controller-gen on demand) into `bin/`.

## Make targets

| Target | What it does |
|---|---|
| `make build` | build `bin/manager` from `./cmd` |
| `make test` | `go test ./...` (envtest tests skip unless configured, see below; `test/e2e` is behind a build tag) |
| `make vet`, `make fmt` | `go vet ./...`, `go fmt ./...` |
| `make generate` | deepcopy code for `api/` (`controller-gen object`) |
| `make manifests` | CRDs, RBAC and webhook manifests into `config/` (run after changing types or kubebuilder markers) |
| `make docker-build IMG=...` | manager image (default `clusterapi-job-provider:dev`) |
| `make install` / `make deploy IMG=...` | CRDs / whole provider (needs cert-manager) into the current cluster |
| `make release VERSION=v0.1.0` | clusterctl assets into `out/` (components, `metadata.yaml`, cluster templates) |
| `make clusterctl-local` | the same, copied to the clusterctl dev repository layout |
| `make examples-images` | build the example recipe images (`EXAMPLES_REGISTRY`, `EXAMPLES_TAG`) |
| `make examples-test` | validate the example JobTemplates and smoke-test the recipe scripts, no Docker needed |
| `make test-e2e` | kind + clusterctl + fake-infra end-to-end test (Docker, Linux) |

## Regenerating

After editing `api/v1alpha1/*.go` (types, `+kubebuilder` markers) or `+kubebuilder:rbac` / `+kubebuilder:webhook` markers in `internal/`:

```sh
make generate manifests
```

Commit the changes of `api/v1alpha1/zz_generated.deepcopy.go` and `config/`. The CRDs carry the label `cluster.x-k8s.io/v1beta2: v1alpha1` (contract) through
`+kubebuilder:metadata`. `metadata.yaml` at the repository root maps release series to the contract.

## Tests

```sh
go test ./...                       # unit tests: engine, pool, webhooks, controllers (fake client), example JobTemplates
make examples-test                  # JobTemplates decode strictly into v1alpha1.JobTemplate + shell recipes against a fake CloudBolt
go vet -tags e2e ./test/e2e/...     # the e2e scaffold must compile
```

- `internal/engine` and `internal/controller` unit tests use a fake client and a fake Job status updater (envtest has no Job controller).
- The envtest-based tests in `internal/controller` need a real kube-apiserver and the CAPI core CRDs:
  ```sh
  export KUBEBUILDER_ASSETS="$(bin/setup-envtest use -p path)"
  export CAPI_CRD_DIR="$(go list -m -f '{{.Dir}}' sigs.k8s.io/cluster-api)/config/crd/bases"   # adapt to where the CAPI CRDs are
  go test ./internal/controller/...
  ```
- `examples/jobtemplates/jobtemplates_test.go` fails when an example JobTemplate has an unknown field, uses a reserved `/run/capi` mount, sets
  `ttlSecondsAfterFinished` or no longer matches the names the cluster templates reference.
- `examples/images/selftest/selftest.sh` runs `cloudbolt-order` and `cloudbolt-decommission` against an in-process fake CloudBolt (a `curl` shim, no network) and checks
  idempotency (a second order run places no second order) and the cloud-config converter.

## Running the controller locally against a kind cluster

Quick loop (controller on your machine, webhooks off):

```sh
kind create cluster --name capj-dev
clusterctl init                                   # CAPI core + CABPK + KCP (+ cert-manager)
make install                                      # the provider CRDs
go run ./cmd --enable-webhooks=false              # reconcile against the kind cluster
kubectl apply -f examples/jobtemplates/ansible-configure.yaml
kubectl apply -f config/samples/infrastructure_v1alpha1_jobhost.yaml
```

Whole provider in the cluster:

```sh
make docker-build IMG=clusterapi-job-provider:dev
kind load docker-image clusterapi-job-provider:dev --name capj-dev
make deploy IMG=clusterapi-job-provider:dev       # cert-manager must be installed (clusterctl init does it)
kubectl -n capj-system logs deploy/capj-controller-manager -f
```

With `clusterctl`, as a user would:

```sh
make clusterctl-local VERSION=v0.1.0              # prints the clusterctl.yaml snippet to add
clusterctl init --infrastructure job:v0.1.0
clusterctl generate cluster demo --infrastructure job:v0.1.0 --flavor dynamic ... | kubectl apply -f -
```

## Trying the whole flow without CloudBolt: fake-infra

The `fake-infra-order` / `fake-infra-delete` recipes make a "VM" out of a kind node container created through the **host Docker socket**, then run the
CABPK bootstrap data in it with a small cloud-config runner. This is how the e2e test runs the whole provider in CI. It is a CI tool: the Job mounts `/var/run/docker.sock` and
runs as root.

How the bootstrap data is run without cloud-init (`examples/images/lib/cloud-config-to-sh.py`), modelled on the CAPI docker provider (CAPD,
`test/infrastructure/docker/internal/provisioning/cloudinit`):

- CAPD understands only the cloud-config modules `write_files` and `runcmd`, applied **in the order of the document**, and ignores the others. The runner does the same and warns about
  ignored modules. `write_files` handles `path`, `content`, `encoding` (text, base64, gzip, gzip+base64), `owner`, `permissions`, `append`. `runcmd` entries run with `sh -c` (string) or as an argv (list).
- Where CAPD turns each action into a `docker exec`, the runner generates **one shell script** and runs it with a single `docker cp` + `docker exec`. Every action is guarded by a marker file under
  `/var/lib/capi/bootstrap`, so a retried Job resumes at the first action that did not finish and never runs `kubeadm init/join` twice.
- Like CAPD (`--docker-compat`), because the "VM" is a container: `--ignore-preflight-errors=SystemVerification,Swap,FileContent--proc-sys-net-bridge-bridge-nf-call-iptables` is added to `kubeadm init/join`;
  the `KubeProxyConfiguration` that skips `nf_conntrack_max` is appended to `/run/kubeadm/kubeadm.yaml`; `criSocket` defaults to containerd and the kubelet extra args
  (`image-gc-high-threshold`, `eviction-hard`, `fail-swap-on`, `cgroup-root`, `runtime-cgroups`) are defaulted in the kubeadm init/join configuration.
- Not handled (also not by CAPD): `users`, `packages`, `ntp`, `bootcmd`, ignition format. The `fake-infra-order` recipe fails on an `ignition` bootstrap format.
- The node container is started like kind starts a node (`--privileged`, `--cgroupns=private`, `/var` volume, `/lib/modules` read-only, tmpfs `/tmp` `/run`), on the `kind` Docker network,
  labelled `capi-machine-uid=<UID>` (that is the idempotency lookup). The kubelet gets `--provider-id=$CAPI_PROVIDER_ID` through `/etc/default/kubelet`.
- The control-plane endpoint has no kube-vip: see `test/e2e/README.md` (reserved static IP added to the single control-plane node).

## Writing and testing a recipe

See [authoring-guide.md](authoring-guide.md). Shell recipes source `examples/images/lib/capi-lib.sh`; test them locally by exporting the `CAPI_*` variables and
`CAPI_TERMINATION_LOG=/tmp/out.json` (and `CAPI_LIB_DIR=examples/images/lib`), as `selftest.sh` does.
