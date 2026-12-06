# End-to-end test

Runs the whole provider without CloudBolt, in CI-friendly fashion: a **kind** management cluster, Cluster API core + CABPK + KCP installed with `clusterctl`, this
provider installed from a **local clusterctl repository built from the working tree**, and a workload cluster whose "VMs" are kind node containers created by the
**fake-infra** recipe through the host Docker socket.

> Status: scaffold. It compiles (`go vet -tags e2e ./test/e2e/...`) and is meant for a Linux machine or CI runner with Docker. It has not been run in the
> authoring sandbox (no Docker there). Expect to adjust timeouts and the CNI manifest on the first real run.

The Go test is behind the build tag `e2e`, so `go test ./...` skips it.

## Flow (what `run.sh` and the test do)

1. `run.sh`: build the manager image (`make docker-build`) and the example images (`make examples-images`).
2. Create the management kind cluster with `kind-config.yaml`, which mounts `/var/run/docker.sock` into the node (the fake-infra Jobs use it through a `hostPath`),
   and load the images.
3. Build the local clusterctl repository (`make release` + `test/e2e/cluster-template-fake-infra.yaml`), then
   `clusterctl init --infrastructure job:<version>`: installs cert-manager, CAPI core, CABPK, KCP and this provider (`capj-system`).
4. Create the test namespace and apply the `fake-infra-order` / `fake-infra-delete` JobTemplates there.
5. Reserve the control-plane endpoint IP in the docker `kind` network (see below) and run `go test -tags e2e ./test/e2e/...`:
   1. `clusterctl generate yaml --from cluster-template-fake-infra.yaml` and `kubectl apply` (Cluster, JobCluster, KubeadmControlPlane, MachineDeployment,
      KubeadmConfigTemplate, two JobMachineTemplates);
   2. wait for `Cluster.status.initialization.infrastructureProvisioned`, then `controlPlaneInitialized`;
   3. fetch the `<cluster>-kubeconfig` Secret, apply a CNI (Calico by default) to the workload cluster;
   4. wait for all Machines `Running`, all workload Nodes `Ready` with `spec.providerID == job://<namespace>/<machine>`, every `JobMachine`
      `provisioned` with `Ready=True`, addresses set and create steps `Succeeded`, and one fake-infra container per machine;
   5. **scale** the `MachineDeployment` from 1 to 2 and repeat the checks;
   6. **delete** the Cluster; wait for it to disappear, for no `JobMachine` to be left and for all node containers to be removed.
6. `run.sh` cleanup: remove leftover `capi-machine-uid` containers and the kind cluster (unless `E2E_SKIP_CLEANUP=true`). On failure, diagnostics (provider logs, pods) go to
   `out/e2e-artifacts`, and the test dumps Cluster API and provider objects and step Job logs there too.

## Running

```sh
make test-e2e                          # = ./test/e2e/run.sh
E2E_SKIP_CLEANUP=true make test-e2e    # keep the cluster for debugging
```

Requirements: Linux, Docker, `kind`, `kubectl`, `clusterctl`, `go`, `make`, `jq`, internet access (CAPI images, cert-manager, `kindest/node`, the Calico manifest;
override with `E2E_CNI_MANIFEST` for an air-gapped run). On macOS and Docker Desktop the container IPs of the `kind` network are not reachable from the host, which the test needs (it talks to
the workload API server at the reserved IP): run it from a Linux VM or CI.

Useful variables: `E2E_CLUSTER` (management cluster name), `IMG`, `EXAMPLES_REGISTRY`/`EXAMPLES_TAG`, `K8S_VERSION` (default `v1.31.4`, used for the kindest/node tag and the
Kubernetes version of the cluster), `VERSION`, `E2E_NAMESPACE`, `E2E_CLUSTER_NAME`, `E2E_STEP_TIMEOUT`, `E2E_DELETE_TIMEOUT`, `E2E_SKIP_DELETE=true`
(skip the final deletion), `E2E_ARTIFACTS`. To run only the Go test against an already prepared management cluster:

```sh
E2E_KUBE_CONTEXT=kind-capj-e2e E2E_CONTROL_PLANE_ENDPOINT_IP=172.18.255.100 \
  go test -tags e2e ./test/e2e/... -v -timeout 60m
```

## Control-plane endpoint without kube-vip (CAPD-style)

The e2e template deliberately leaves kube-vip out (it is a real-network L2 mechanism). It follows the CAPD idea of using the Docker `kind` network instead:

- `CONTROL_PLANE_ENDPOINT_IP` is a static IP **reserved for the cluster** inside the `kind` network subnet, outside the range Docker allocates to containers. `run.sh` takes the IPv4 subnet of
  the `kind` network (typically `172.18.0.0/16`) and uses `<a>.<b>.255.100`.
- It is set on `JobCluster.spec.controlPlaneEndpoint` (port 6443), added to the API server `certSANs`, and passed to the control-plane `JobMachineTemplate` as the param
  `control_plane_vip`. The `fake-infra-order` recipe adds it as a **secondary IP of `eth0`** of the control-plane node container (`ip addr add <ip>/32 dev eth0`).
  The management cluster (and the test, on Linux) reach it over the same bridge.
- This only works with **one control-plane replica** (a second node would claim the same IP). The e2e uses exactly one. Real clusters use kube-vip, see
  `templates/cluster-template-dynamic.yaml`.
- It is not production advice, and it is not a test of kube-vip or of kubeadm >= 1.29 `super-admin.conf` handling.

## What this test does not cover

Pool mode (`JobHost` claim, release, quarantine), `JobMachineTemplate` immutability, pause, MachineHealthCheck remediation, upgrades, ClusterClass, the CloudBolt and
Ansible recipes. Pool mode and the retry annotation are the natural next scenarios: the fake-infra "hosts" could be pre-created node containers declared as `JobHost`s.
