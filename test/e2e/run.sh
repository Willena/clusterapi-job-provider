#!/usr/bin/env bash
# End-to-end test driver: kind management cluster + CAPI core/CABPK/KCP + this provider (from a local
# clusterctl repository) + the fake-infra recipe, then the Go test in this directory.
# Linux with Docker only (the test reaches the kind node containers on their bridge IPs).
# See test/e2e/README.md. Not runnable in sandboxes without Docker.
#
# Environment (all optional):
#   E2E_CLUSTER           management kind cluster name           [capj-e2e]
#   IMG                   manager image                          [clusterapi-job-provider:e2e]
#   EXAMPLES_REGISTRY, EXAMPLES_TAG   fake-infra image coordinates (must match examples/jobtemplates) [see Makefile]
#   K8S_VERSION           workload Kubernetes version (kindest/node tag) [v1.31.4]
#   VERSION               provider version in the local repository [v0.1.0]
#   E2E_NAMESPACE, E2E_CLUSTER_NAME   [e2e, fake]
#   E2E_CNI_MANIFEST      CNI manifest applied to the workload cluster [calico]
#   E2E_ARTIFACTS         directory where diagnostics are written [<repo>/out/e2e-artifacts]
#   E2E_SKIP_CLEANUP=true keep the management cluster and the containers after the run
#   E2E_REUSE_CLUSTER=true  reuse an existing management cluster of that name
set -euo pipefail

ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"
E2E_CLUSTER="${E2E_CLUSTER:-capj-e2e}"
IMG="${IMG:-clusterapi-job-provider:e2e}"
EXAMPLES_REGISTRY="${EXAMPLES_REGISTRY:-ghcr.io/willena/clusterapi-job-provider/examples}"
EXAMPLES_TAG="${EXAMPLES_TAG:-dev}"
K8S_VERSION="${K8S_VERSION:-v1.31.4}"
VERSION="${VERSION:-v0.1.0}"
E2E_NAMESPACE="${E2E_NAMESPACE:-e2e}"
E2E_CLUSTER_NAME="${E2E_CLUSTER_NAME:-fake}"
E2E_ARTIFACTS="${E2E_ARTIFACTS:-$ROOT/out/e2e-artifacts}"
WORKDIR="$(mktemp -d)"
KCTX="kind-$E2E_CLUSTER"

log() { printf '\n==> %s\n' "$*"; }
need() { command -v "$1" >/dev/null 2>&1 || { echo "missing required tool: $1" >&2; exit 1; }; }
for tool in docker kind kubectl clusterctl go make jq; do need "$tool"; done
docker info >/dev/null 2>&1 || { echo "the Docker daemon is not reachable" >&2; exit 1; }

cleanup() {
  local rc=$?
  if [ "$rc" -ne 0 ]; then
    log "failed (rc=$rc): collecting diagnostics into $E2E_ARTIFACTS"
    mkdir -p "$E2E_ARTIFACTS"
    kubectl --context "$KCTX" get pods -A -o wide >"$E2E_ARTIFACTS/pods.txt" 2>&1 || true
    kubectl --context "$KCTX" -n capj-system logs deploy/capj-controller-manager --tail=-1 >"$E2E_ARTIFACTS/provider.log" 2>&1 || true
  fi
  if [ "${E2E_SKIP_CLEANUP:-false}" != true ]; then
    log "cleaning up"
    # Fake VMs created through the host Docker daemon are not removed with the kind cluster.
    docker ps -aq --filter "label=capi-machine-uid" | xargs -r docker rm -f -v >/dev/null 2>&1 || true
    [ "${E2E_REUSE_CLUSTER:-false}" = true ] || kind delete cluster --name "$E2E_CLUSTER" >/dev/null 2>&1 || true
    rm -rf "$WORKDIR"
  fi
  exit "$rc"
}
trap cleanup EXIT

log "building the manager image $IMG and the example images"
make -C "$ROOT" docker-build IMG="$IMG"
make -C "$ROOT" examples-images EXAMPLES_REGISTRY="$EXAMPLES_REGISTRY" EXAMPLES_TAG="$EXAMPLES_TAG"

log "management cluster $E2E_CLUSTER"
if ! kind get clusters | grep -qx "$E2E_CLUSTER"; then
  kind create cluster --name "$E2E_CLUSTER" --config "$ROOT/test/e2e/kind-config.yaml" --wait 120s
fi
kind load docker-image "$IMG" --name "$E2E_CLUSTER"
kind load docker-image "$EXAMPLES_REGISTRY/fake-infra:$EXAMPLES_TAG" --name "$E2E_CLUSTER"
# The kind node image of the workload nodes is pulled by the host Docker daemon (fake-infra uses its socket).
docker pull "kindest/node:$K8S_VERSION"

log "local clusterctl repository for the provider $VERSION"
make -C "$ROOT" release IMG="$IMG" VERSION="$VERSION" OUT_DIR="$WORKDIR/out"
REPO="$WORKDIR/repo/infrastructure-job/$VERSION"
mkdir -p "$REPO"
cp "$WORKDIR"/out/infrastructure-components.yaml "$WORKDIR"/out/metadata.yaml "$WORKDIR"/out/cluster-template*.yaml "$REPO/"
cp "$ROOT/test/e2e/cluster-template-fake-infra.yaml" "$REPO/"
cat >"$WORKDIR/clusterctl.yaml" <<YAML
providers:
  - name: job
    type: InfrastructureProvider
    url: file://$REPO/infrastructure-components.yaml
YAML

log "clusterctl init (CAPI core + CABPK + KCP + this provider)"
clusterctl init --config "$WORKDIR/clusterctl.yaml" --kubeconfig-context "$KCTX" --infrastructure "job:$VERSION" --wait-providers
kubectl --context "$KCTX" -n capj-system rollout status deploy/capj-controller-manager --timeout=180s

log "fake-infra JobTemplates in namespace $E2E_NAMESPACE"
kubectl --context "$KCTX" create namespace "$E2E_NAMESPACE" --dry-run=client -o yaml | kubectl --context "$KCTX" apply -f -
kubectl --context "$KCTX" -n "$E2E_NAMESPACE" apply \
  -f "$ROOT/examples/jobtemplates/fake-infra-order.yaml" -f "$ROOT/examples/jobtemplates/fake-infra-delete.yaml"

log "reserving the control-plane endpoint IP in the kind network"
SUBNET="$(docker network inspect kind -f '{{range .IPAM.Config}}{{println .Subnet}}{{end}}' | grep -E '^[0-9]+\.[0-9]+\.' | head -n1)"
[ -n "$SUBNET" ] || { echo "cannot find the IPv4 subnet of the docker network 'kind'" >&2; exit 1; }
# <a>.<b>.255.100: far above the addresses Docker allocates from the bottom of the subnet (assumes a /16).
VIP="$(echo "$SUBNET" | awk -F'[./]' '{printf "%s.%s.255.100", $1, $2}')"
echo "subnet $SUBNET, control-plane endpoint IP $VIP"

log "go test"
cd "$ROOT"
E2E_CLUSTER="$E2E_CLUSTER" E2E_KUBE_CONTEXT="$KCTX" E2E_NAMESPACE="$E2E_NAMESPACE" E2E_CLUSTER_NAME="$E2E_CLUSTER_NAME" \
E2E_K8S_VERSION="$K8S_VERSION" E2E_CONTROL_PLANE_ENDPOINT_IP="$VIP" E2E_ARTIFACTS="$E2E_ARTIFACTS" \
E2E_TEMPLATE="$ROOT/test/e2e/cluster-template-fake-infra.yaml" \
  go test -tags e2e ./test/e2e/... -v -count=1 -timeout 60m
