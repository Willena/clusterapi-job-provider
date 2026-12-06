CONTROLLER_GEN ?= $(CURDIR)/bin/controller-gen
IMG ?= clusterapi-job-provider:dev

ENVTEST ?= $(CURDIR)/bin/setup-envtest
CONTROLLER_GEN_VERSION ?= v0.23.0

.PHONY: generate manifests build test fmt vet docker-build tools
tools: $(CONTROLLER_GEN) $(ENVTEST) ## Install controller-gen and setup-envtest into bin/.

$(CONTROLLER_GEN):
	GOBIN=$(CURDIR)/bin go install sigs.k8s.io/controller-tools/cmd/controller-gen@$(CONTROLLER_GEN_VERSION)

$(ENVTEST):
	GOBIN=$(CURDIR)/bin go install sigs.k8s.io/controller-runtime/tools/setup-envtest@latest

generate: $(CONTROLLER_GEN)
	$(CONTROLLER_GEN) object:headerFile="hack/boilerplate.go.txt" paths="./api/..."

manifests: $(CONTROLLER_GEN)
	$(CONTROLLER_GEN) rbac:roleName=manager-role crd webhook paths="./api/..." paths="./internal/..." \
		output:crd:artifacts:config=config/crd/bases \
		output:rbac:artifacts:config=config/rbac \
		output:webhook:artifacts:config=config/webhook

build:
	go build -o bin/manager ./cmd

test:
	go test ./...

fmt:
	go fmt ./...

vet:
	go vet ./...

docker-build:
	docker build -t $(IMG) .

##@ Packaging

# kubectl bundles kustomize; set KUSTOMIZE=kustomize build to use a standalone binary.
KUSTOMIZE ?= kubectl kustomize
KUBECTL ?= kubectl

# Release version, used by the clusterctl layout targets. clusterctl requires a semver tag.
VERSION ?= v0.1.0
OUT_DIR ?= $(CURDIR)/out
# Name of the provider in clusterctl (type infrastructure => repository dir infrastructure-job).
CLUSTERCTL_PROVIDER ?= job
CLUSTERCTL_DEV_REPO ?= $(HOME)/.cluster-api/dev-repository/infrastructure-$(CLUSTERCTL_PROVIDER)/$(VERSION)

.PHONY: install uninstall deploy undeploy kustomize-default release-manifests release clusterctl-local clean-out

install: manifests ## Install the CRDs into the current cluster.
	$(KUSTOMIZE) config/crd | $(KUBECTL) apply -f -

uninstall: ## Remove the CRDs from the current cluster.
	$(KUSTOMIZE) config/crd | $(KUBECTL) delete --ignore-not-found -f -

kustomize-default: manifests ## Print the full provider manifests with IMG as the manager image.
	@$(KUSTOMIZE) config/default | sed 's|image: controller:latest|image: $(IMG)|'

deploy: manifests ## Deploy the provider (needs cert-manager) into the current cluster.
	$(MAKE) --no-print-directory kustomize-default | $(KUBECTL) apply -f -

undeploy: ## Remove the provider from the current cluster.
	$(MAKE) --no-print-directory kustomize-default | $(KUBECTL) delete --ignore-not-found -f -

release-manifests: manifests ## Write out/infrastructure-components.yaml (clusterctl components file).
	mkdir -p $(OUT_DIR)
	$(KUSTOMIZE) config/default > $(OUT_DIR)/infrastructure-components.yaml.tmp
	sed 's|image: controller:latest|image: $(IMG)|' $(OUT_DIR)/infrastructure-components.yaml.tmp > $(OUT_DIR)/infrastructure-components.yaml
	rm -f $(OUT_DIR)/infrastructure-components.yaml.tmp

release: release-manifests ## Write all clusterctl release assets into out/.
	cp metadata.yaml $(OUT_DIR)/metadata.yaml
	cp templates/cluster-template.yaml templates/cluster-template-dynamic.yaml templates/cluster-template-pool-power.yaml $(OUT_DIR)/

clusterctl-local: release ## Copy the release assets into the clusterctl dev repository layout (optional).
	mkdir -p $(CLUSTERCTL_DEV_REPO)
	cp $(OUT_DIR)/infrastructure-components.yaml $(OUT_DIR)/metadata.yaml \
		$(OUT_DIR)/cluster-template.yaml $(OUT_DIR)/cluster-template-dynamic.yaml $(OUT_DIR)/cluster-template-pool-power.yaml $(CLUSTERCTL_DEV_REPO)/
	@echo "Add this provider to ~/.cluster-api/clusterctl.yaml, then run: clusterctl init --infrastructure $(CLUSTERCTL_PROVIDER):$(VERSION)"
	@echo "providers:"
	@echo "  - name: \"$(CLUSTERCTL_PROVIDER)\""
	@echo "    url: \"file://$(CLUSTERCTL_DEV_REPO)/infrastructure-components.yaml\""
	@echo "    type: \"InfrastructureProvider\""

clean-out: ## Remove generated release assets.
	rm -rf $(OUT_DIR)

##@ Examples and e2e (examples/**, test/e2e/**)

EXAMPLES_REGISTRY ?= ghcr.io/willena/clusterapi-job-provider/examples
EXAMPLES_TAG ?= dev
EXAMPLE_IMAGES ?= ansible-configure host-power cloudbolt terraform fake-infra

.PHONY: examples-images examples-test test-e2e

examples-images: ## Build the example recipe images (build context: examples/).
	@for i in $(EXAMPLE_IMAGES); do \
		echo "==> $(EXAMPLES_REGISTRY)/$$i:$(EXAMPLES_TAG)"; \
		docker build -f examples/images/$$i/Dockerfile -t $(EXAMPLES_REGISTRY)/$$i:$(EXAMPLES_TAG) examples || exit 1; \
	done

examples-test: ## Validate the example JobTemplates and smoke-test the recipe scripts (no Docker needed).
	go test ./examples/...
	examples/images/selftest/selftest.sh

test-e2e: ## Run the kind + clusterctl e2e test with the fake-infra recipe (needs Docker, kind, kubectl, clusterctl).
	./test/e2e/run.sh
