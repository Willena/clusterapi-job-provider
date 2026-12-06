# clusterapi-job-provider

A generic [Cluster API](https://cluster-api.sigs.k8s.io) **infrastructure provider** that runs **user-defined Kubernetes Jobs** at the right points of the CAPI
lifecycle. It is not tied to Ansible, Terraform or any VM provider: all of that lives in the Job images and manifests (`JobTemplate`s), never in the Go controller.

It makes an on-premise Kubernetes cluster dynamic (scale, replace and upgrade nodes through Cluster API) with two ways of getting a host:

- **Pool mode**: pre-provisioned hosts (`JobHost`) are claimed, prepared by a `configure` Job (for example Ansible) and reset on release. Fast.
- **Dynamic mode**: a VM is ordered on demand (for example through CloudBolt's REST API or its Terraform provider), then configured.

Cluster API contract **v1beta2**, API group `infrastructure.cluster.x-k8s.io`, version `v1alpha1`. Machine infrastructure only (`JobCluster` + `JobMachine`);
bootstrap and control plane stay with kubeadm (CABPK + KCP), with kube-vip as a static pod from the KCP `files`.

| Kind | Role |
|---|---|
| `JobCluster`, `JobClusterTemplate` | endpoint, failure domains, optional cluster-level steps |
| `JobMachine`, `JobMachineTemplate` | create / delete step lists, params, sizing (`flavor` and `resources`), host selector, state PVC |
| `JobTemplate` | reusable, immutable Job definition referenced from steps (not the same thing as `JobMachineTemplate`) |
| `JobHost` | one host of the pool |

## Status

Early (`v1alpha1`, not released). Implemented in this repository: API types and CRDs, step engine, `JobCluster`/`JobMachine`/`JobHost`/`JobMachineTemplate`
controllers, pool claim/release/quarantine, webhooks (spec validation, template immutability), clusterctl packaging and templates, reference recipes, docs, and an e2e scaffold.
Reference recipes: the Ansible host-prep path and the fake-infra (kind) path are the ones meant to be exercised end to end; the CloudBolt REST and Terraform recipes
were only tested against a fake CloudBolt and must be validated against a real installation. The e2e scaffold compiles but has not been run yet.

## Quick start

Prerequisites: a management cluster (anywhere that can reach the workload network) with a default `StorageClass` if you use `spec.state`, cert-manager, and Cluster API core +
CABPK + KCP. `clusterctl init` installs those.

```sh
# 0. build and publish the provider and the recipe images (or: make docker-build deploy for a local try-out)
make docker-build IMG=ghcr.io/willena/clusterapi-job-provider:v0.1.0
docker push ghcr.io/willena/clusterapi-job-provider:v0.1.0
make examples-images EXAMPLES_REGISTRY=ghcr.io/willena/clusterapi-job-provider/examples EXAMPLES_TAG=v0.1.0   # builds only
for i in ansible-configure host-power cloudbolt terraform fake-infra; do docker push ghcr.io/willena/clusterapi-job-provider/examples/$i:v0.1.0; done
# then edit the image refs in examples/jobtemplates

# 1. install the provider with clusterctl (see docs/development.md for a local clusterctl repository)
make release IMG=ghcr.io/willena/clusterapi-job-provider:v0.1.0 VERSION=v0.1.0
clusterctl init --infrastructure job:v0.1.0
```

### Pool mode

```sh
export NAMESPACE=demo
kubectl create namespace $NAMESPACE

# 2. the recipes (host prep and reset)
kubectl apply -n $NAMESPACE -f examples/jobtemplates/ansible-configure.yaml -f examples/jobtemplates/ansible-reset.yaml

# 3. the hosts: a JobHost per machine, with an SSH credentials Secret (see docs/pool-mode.md)
kubectl create secret generic host-21-ssh -n $NAMESPACE --from-file=ssh-privatekey=$HOME/.ssh/id_ed25519 --from-literal=username=ubuntu
kubectl apply -n $NAMESPACE -f config/samples/infrastructure_v1alpha1_jobhost.yaml   # adapt the address, labels and capacity

# 4. the cluster (VIP = free address in the nodes' L2 network, used by kube-vip)
export CLUSTER_NAME=demo KUBERNETES_VERSION=v1.31.4 CONTROL_PLANE_MACHINE_COUNT=1 WORKER_MACHINE_COUNT=1 CONTROL_PLANE_ENDPOINT_HOST=10.0.0.100
clusterctl generate cluster $CLUSTER_NAME --infrastructure job:v0.1.0 --target-namespace $NAMESPACE | kubectl apply -f -   # template: templates/cluster-template.yaml

kubectl -n $NAMESPACE get cluster,machines,jobmachines,jobhosts
clusterctl get kubeconfig $CLUSTER_NAME -n $NAMESPACE > $CLUSTER_NAME.kubeconfig   # then install a CNI
```

To power-cycle the hosts (off when released, booted on each claim: `[power-on, configure]` / `[reset, power-off]`), also apply
`examples/jobtemplates/host-power-*.yaml`, give each `JobHost` a `bmc_address` var and BMC credentials in its Secret, and use `--flavor pool-power`
([docs/pool-mode.md](docs/pool-mode.md#variant-power-cycle-the-hosts-between-two-claims)).

### Dynamic mode (CloudBolt)

```sh
kubectl apply -n $NAMESPACE -f examples/jobtemplates/cloudbolt-order.yaml \
                            -f examples/jobtemplates/cloudbolt-decommission.yaml \
                            -f examples/jobtemplates/ansible-configure.yaml
kubectl create secret generic cloudbolt-credentials -n $NAMESPACE --from-literal=url=https://cloudbolt.example.com \
  --from-literal=username=capi --from-literal=password=...
kubectl create secret generic vm-ssh-credentials -n $NAMESPACE --from-file=ssh-privatekey=$HOME/.ssh/id_ed25519 --from-literal=username=ubuntu

# set the recipe params your CloudBolt needs (group, blueprint, environment...) on the JobMachineTemplates, see the header of cloudbolt-order.yaml
clusterctl generate cluster $CLUSTER_NAME --infrastructure job:v0.1.0 --flavor dynamic --target-namespace $NAMESPACE | kubectl apply -f -
```

Each machine runs `[order-vm, configure]`; deleting it runs `[decommission]`. Sizing is a `flavor`, explicit `resources`, or both; the recipe decides the precedence.

### Try it without any infrastructure (kind + fake-infra)

`make test-e2e` builds everything, creates a kind management cluster and a workload cluster whose nodes are kind containers (Linux with Docker). See
[test/e2e/README.md](test/e2e/README.md).

## Documentation

| | |
|---|---|
| [docs/contract.md](docs/contract.md) | what the controller guarantees to Jobs: env vars, volumes, output JSON, naming, ordering, retry annotation, failure, pause, deletion, JobHost lifecycle |
| [docs/authoring-guide.md](docs/authoring-guide.md) | writing recipes: idempotency, timeouts, outputs, state PVC and `clusterctl move`, secrets, sizing, immutability |
| [docs/pool-mode.md](docs/pool-mode.md) | `JobHost`, claim and release, quarantine and recovery |
| [docs/architecture.md](docs/architecture.md) | responsibility split, reconcile flows (mermaid), security model |
| [docs/development.md](docs/development.md) | build, make targets, tests, regeneration, local runs, fake-infra |
| [examples/README.md](examples/README.md) | reference recipes, images and host-prep playbooks |
| [plan/clusterapi-job-provider.md](plan/clusterapi-job-provider.md) | design decisions, contract checklist, milestones |

## License

No license file yet.
