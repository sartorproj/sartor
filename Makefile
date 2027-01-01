# Image URL to use all building/pushing image targets
IMG ?= controller:latest
SERVER_IMG ?= server:latest
AGENT_IMG ?= agent:latest
UI_IMG ?= sartor-ui:test

# Version information baked into the binaries via -ldflags.
VERSION ?= $(shell git describe --tags --always --dirty 2>/dev/null || echo dev)
COMMIT ?= $(shell git rev-parse HEAD 2>/dev/null || echo unknown)
DATE ?= $(shell date -u +%Y-%m-%dT%H:%M:%SZ)
DOCKER_BUILD_ARGS ?= --build-arg VERSION=$(VERSION) --build-arg COMMIT=$(COMMIT) --build-arg DATE=$(DATE)

# Get the currently used golang install path (in GOPATH/bin, unless GOBIN is set)
ifeq (,$(shell go env GOBIN))
GOBIN=$(shell go env GOPATH)/bin
else
GOBIN=$(shell go env GOBIN)
endif

# CONTAINER_TOOL defines the container tool to be used for building images.
# Be aware that the target commands are only tested with Docker which is
# scaffolded by default. However, you might want to replace it to use other
# tools. (i.e. podman)
CONTAINER_TOOL ?= docker

# Setting SHELL to bash allows bash commands to be executed by recipes.
# Options are set to exit when a recipe line exits non-zero or a piped command fails.
SHELL = /usr/bin/env bash -o pipefail
.SHELLFLAGS = -ec

.PHONY: all
all: build

##@ General

# The help target prints out all targets with their descriptions organized
# beneath their categories. The categories are represented by '##@' and the
# target descriptions by '##'. The awk command is responsible for reading the
# entire set of makefiles included in this invocation, looking for lines of the
# file as xyz: ## something, and then pretty-format the target and help. Then,
# if there's a line with ##@ something, that gets pretty-printed as a category.
# More info on the usage of ANSI control characters for terminal formatting:
# https://en.wikipedia.org/wiki/ANSI_escape_code#SGR_parameters
# More info on the awk command:
# http://linuxcommand.org/lc3_adv_awk.php

.PHONY: help
help: ## Display this help.
	@awk 'BEGIN {FS = ":.*##"; printf "\nUsage:\n  make \033[36m<target>\033[0m\n"} /^[a-zA-Z_0-9-]+:.*?##/ { printf "  \033[36m%-15s\033[0m %s\n", $$1, $$2 } /^##@/ { printf "\n\033[1m%s\033[0m\n", substr($$0, 5) } ' $(MAKEFILE_LIST)

##@ Development

.PHONY: manifests
manifests: controller-gen ## Generate WebhookConfiguration, ClusterRole and CustomResourceDefinition objects.
	"$(CONTROLLER_GEN)" rbac:roleName=manager-role crd webhook paths="./..." output:crd:artifacts:config=config/crd/bases

.PHONY: generate
generate: controller-gen ## Generate code containing DeepCopy, DeepCopyInto, and DeepCopyObject method implementations.
	"$(CONTROLLER_GEN)" object:headerFile="hack/boilerplate.go.txt" paths="./..."

.PHONY: generate-api
generate-api: oapi-codegen ## Generate the code of the API v2 from api/openapi/v2.yaml.
	cd api/openapi && "$(OAPI_CODEGEN)" -config config.yaml v2.yaml

.PHONY: generate-proto
generate-proto: buf protoc-gen-go protoc-gen-go-grpc ## Generate the code of the agent's protocol from api/agent/v1.
	PATH="$(LOCALBIN):$$PATH" "$(BUF)" generate

.PHONY: lint-proto
lint-proto: buf ## Lint the agent's protocol.
	"$(BUF)" lint

# What to compare the protocol with.
PROTO_AGAINST ?= .git#branch=main
.PHONY: breaking-proto
breaking-proto: buf ## Check that the agent's protocol still works with older versions.
	"$(BUF)" breaking --against "$(PROTO_AGAINST)"

.PHONY: fmt
fmt: ## Run go fmt against code.
	go fmt ./...

.PHONY: vet
vet: ## Run go vet against code.
	go vet ./...

.PHONY: test
test: manifests generate fmt vet ## Run unit tests.
	go test -v -race -coverpkg=./... -coverprofile=coverage.out -covermode=atomic ./...

.PHONY: test-unit
test-unit: ## Run unit tests only (no envtest).
	go test -v -race -coverprofile=coverage-unit.out -covermode=atomic $$(go list ./... | grep -v /controller)

.PHONY: test-integration
test-integration: manifests generate fmt vet setup-envtest ## Run integration tests with envtest.
	KUBEBUILDER_ASSETS="$(shell "$(ENVTEST)" use $(ENVTEST_K8S_VERSION) --bin-dir "$(LOCALBIN)" -p path)" go test -v -race -coverprofile=coverage-integration.out -covermode=atomic ./internal/controller/...

.PHONY: test-coverage
test-coverage: test ## Generate test coverage report.
	go tool cover -html=coverage.out -o coverage.html
	@echo "Coverage report generated: coverage.html"

# TODO(user): To use a different vendor for e2e tests, modify the setup under 'tests/e2e'.
# The default setup assumes Kind is pre-installed and builds/loads the Manager Docker image locally.
# CertManager is installed by default; skip with:
# - CERT_MANAGER_INSTALL_SKIP=true
KIND_CLUSTER ?= sartorproj-test-e2e

.PHONY: setup-test-e2e
setup-test-e2e: ## Set up a Kind cluster for e2e tests if it does not exist
	@command -v $(KIND) >/dev/null 2>&1 || { \
		echo "Kind is not installed. Please install Kind manually."; \
		exit 1; \
	}
	@case "$$($(KIND) get clusters)" in \
		*"$(KIND_CLUSTER)"*) \
			echo "Kind cluster '$(KIND_CLUSTER)' already exists. Skipping creation." ;; \
		*) \
			echo "Creating Kind cluster '$(KIND_CLUSTER)'..."; \
			$(KIND) create cluster --name $(KIND_CLUSTER) ;; \
	esac

.PHONY: test-e2e
test-e2e: setup-test-e2e manifests generate fmt vet ## Run the e2e tests. Expected an isolated environment using Kind.
	KIND=$(KIND) KIND_CLUSTER=$(KIND_CLUSTER) go test -tags=e2e ./test/e2e/ -v -ginkgo.v

##@ Real tools

# A kubeconfig of its own, so that these targets never reach another cluster.
INTEGRATION_CLUSTER ?= sartor-integration
INTEGRATION_KUBECONFIG ?= $(LOCALBIN)/integration.kubeconfig
INTEGRATION_ENV = PATH="$(LOCALBIN)/integration:$$PATH" SARTOR_INTEGRATION_KUBECONFIG="$(abspath $(INTEGRATION_KUBECONFIG))"

.PHONY: integration-tools
integration-tools: $(LOCALBIN) ## Download the kind, kubectl and helm of the test cluster.
	./test/integration-env/tools.sh "$(LOCALBIN)/integration"

.PHONY: integration-cluster
integration-cluster: integration-tools ## Create a test cluster for the real tools with kind.
	. ./test/integration-env/versions.env && $(INTEGRATION_ENV) \
		kind create cluster --name $(INTEGRATION_CLUSTER) --image "$$NODE_IMAGE" --kubeconfig "$(INTEGRATION_KUBECONFIG)" --wait 2m

.PHONY: integration-metrics
integration-metrics: integration-tools ## Install Prometheus, Alertmanager, ClickHouse and Loki in the test cluster.
	$(INTEGRATION_ENV) ./test/integration-env/up.sh metrics

.PHONY: integration-kargo
integration-kargo: integration-tools ## Install Kargo, cert-manager and Argo CD in the test cluster.
	$(INTEGRATION_ENV) ./test/integration-env/up.sh kargo

.PHONY: integration-sartor
integration-sartor: integration-tools ## Build Sartor's server and agent and install them in the test cluster.
	$(CONTAINER_TOOL) build -f Dockerfile.server -t sartor-server:integration .
	$(CONTAINER_TOOL) build -f Dockerfile.agent -t sartor-agent:integration .
	$(INTEGRATION_ENV) kind load docker-image sartor-server:integration sartor-agent:integration --name $(INTEGRATION_CLUSTER)
	$(INTEGRATION_ENV) ./test/integration-env/up.sh sartor

.PHONY: test-integration-metrics
test-integration-metrics: ## Test Sartor with the real Prometheus, Alertmanager, ClickHouse and Loki.
	$(INTEGRATION_ENV) go test ./test/integration-env/ -run '^(TestMetricsSources|TestLogSources|TestAlertLogSources|TestAlertStory)$$' -count=1 -v -timeout 25m

.PHONY: test-integration-messages
test-integration-messages: ## Test what Sartor sends to fakes of Slack and Microsoft Teams.
	$(INTEGRATION_ENV) go test ./test/integration-env/ -run '^TestMessages$$' -count=1 -v -timeout 20m

.PHONY: test-integration-kargo
test-integration-kargo: ## Test with the real Kargo and Argo CD.
	$(INTEGRATION_ENV) go test ./test/integration-env/ -run '^TestKargo$$' -count=1 -v -timeout 15m

KEDA_VERSION ?= 2.21.2
KEDA_TEST ?= TestOutages

.PHONY: keda-clusters
keda-clusters: integration-tools ## Create two test clusters with KEDA_VERSION of KEDA.
	PATH="$(LOCALBIN)/integration:$$PATH" ./test/keda/up.sh sartor-keda-east $(KEDA_VERSION) "$(LOCALBIN)/keda-east.kubeconfig"
	PATH="$(LOCALBIN)/integration:$$PATH" ./test/keda/up.sh sartor-keda-west $(KEDA_VERSION) "$(LOCALBIN)/keda-west.kubeconfig"

.PHONY: test-keda
test-keda: ## Run KEDA_TEST with the real KEDA; it needs SARTOR_TEST_DATABASE_URL.
	PATH="$(LOCALBIN)/integration:$$PATH" SARTOR_KEDA_KUBECONFIG="$(LOCALBIN)/keda-east.kubeconfig" \
		SARTOR_KEDA_KUBECONFIG_2="$(LOCALBIN)/keda-west.kubeconfig" SARTOR_KEDA_ARTIFACTS="$(LOCALBIN)/keda-artifacts" \
		go test ./test/keda/ -run '^$(KEDA_TEST)$$' -count=1 -v -timeout 65m

.PHONY: keda-clusters-down
keda-clusters-down: integration-tools ## Delete the test clusters with KEDA.
	PATH="$(LOCALBIN)/integration:$$PATH" kind delete clusters sartor-keda-east sartor-keda-west

.PHONY: integration-cluster-down
integration-cluster-down: integration-tools ## Delete the test cluster of the real tools.
	$(INTEGRATION_ENV) kind delete cluster --name $(INTEGRATION_CLUSTER) --kubeconfig "$(INTEGRATION_KUBECONFIG)"

##@ Web UI

# These need Bun (https://bun.sh), and the browser tests and the image need Docker.
.PHONY: ui-install
ui-install: ## Install what the UI needs.
	cd ui && bun install --frozen-lockfile

.PHONY: ui-dev
ui-dev: ui-install ## Run the UI from your host, with the API server on port 8080.
	cd ui && bun run dev

.PHONY: ui-dev-mock
ui-dev-mock: ui-install ## Run the UI from your host with invented data, without a server.
	cd ui && bun run dev:mock

.PHONY: ui-build
ui-build: ui-install ## Build the UI into ui/dist.
	cd ui && bun run build

.PHONY: ui-lint
ui-lint: ui-install ## Check the API types, the code and the types of the UI.
	cd ui && bun run api:check && bun run lint && bun run tsc -b

.PHONY: ui-test
ui-test: ui-install ## Run the unit tests of the UI.
	cd ui && bun run test

.PHONY: ui-test-e2e
ui-test-e2e: ui-install ## Run the browser tests of the UI.
	cd ui && bun run test:e2e

.PHONY: docker-build-ui
docker-build-ui: ## Build docker image with the UI.
	$(CONTAINER_TOOL) build -t ${UI_IMG} ui

.PHONY: ui-test-image
ui-test-image: docker-build-ui ## Build the image of the UI and test it.
	cd ui && tests/image-smoke.sh ${UI_IMG}

##@ Pre-commit

.PHONY: pre-commit-install
pre-commit-install: ## Install pre-commit hooks
	@command -v pre-commit >/dev/null 2>&1 || { \
		echo "Installing pre-commit..."; \
		pip install pre-commit || brew install pre-commit; \
	}
	pre-commit install
	pre-commit install --hook-type commit-msg
	@echo "Pre-commit hooks installed successfully!"

.PHONY: pre-commit-run
pre-commit-run: ## Run pre-commit on all files
	pre-commit run --all-files

.PHONY: pre-commit-update
pre-commit-update: ## Update pre-commit hooks to latest versions
	pre-commit autoupdate
	$(MAKE) cleanup-test-e2e

.PHONY: cleanup-test-e2e
cleanup-test-e2e: ## Tear down the Kind cluster used for e2e tests
	@$(KIND) delete cluster --name $(KIND_CLUSTER)

.PHONY: lint
lint: golangci-lint ## Run golangci-lint linter
	"$(GOLANGCI_LINT)" run

.PHONY: lint-fix
lint-fix: golangci-lint ## Run golangci-lint linter and perform fixes
	"$(GOLANGCI_LINT)" run --fix

.PHONY: lint-config
lint-config: golangci-lint ## Verify golangci-lint linter configuration
	"$(GOLANGCI_LINT)" config verify

##@ Build

.PHONY: build
build: build-controller build-server build-agent build-cli ## Build all binaries.

.PHONY: build-controller
build-controller: manifests generate fmt vet ## Build controller binary.
	go build -o bin/controller ./cmd/controller

.PHONY: build-server
build-server: fmt vet ## Build server binary.
	go build -o bin/server ./cmd/server

.PHONY: build-agent
build-agent: fmt vet ## Build agent binary.
	go build -o bin/agent ./cmd/agent

.PHONY: build-cli
build-cli: fmt vet ## Build the sartor command line.
	go build -o bin/sartor ./cmd/sartor

.PHONY: run
run: run-controller ## Run the controller from your host (alias for run-controller).

.PHONY: run-controller
run-controller: manifests generate fmt vet ## Run the controller from your host.
	go run ./cmd/controller

.PHONY: run-server
run-server: fmt vet ## Run the server from your host.
	go run ./cmd/server

# The Dockerfiles require BuildKit (default in Docker 23+). To build for another platform
# use --platform (i.e. docker build --platform linux/arm64); Go cross-compiles, no emulation needed.
# More info: https://docs.docker.com/develop/develop-images/build_enhancements/
.PHONY: docker-build
docker-build: ## Build docker image with the manager.
	$(CONTAINER_TOOL) build $(DOCKER_BUILD_ARGS) -t ${IMG} .

.PHONY: docker-build-server
docker-build-server: ## Build docker image with the API server.
	$(CONTAINER_TOOL) build $(DOCKER_BUILD_ARGS) -t ${SERVER_IMG} -f Dockerfile.server .

.PHONY: docker-build-agent
docker-build-agent: ## Build docker image with the agent.
	$(CONTAINER_TOOL) build $(DOCKER_BUILD_ARGS) -t ${AGENT_IMG} -f Dockerfile.agent .

.PHONY: docker-push
docker-push: ## Push docker image with the manager.
	$(CONTAINER_TOOL) push ${IMG}

.PHONY: docker-push-server
docker-push-server: ## Push docker image with the API server.
	$(CONTAINER_TOOL) push ${SERVER_IMG}

.PHONY: docker-push-agent
docker-push-agent: ## Push docker image with the agent.
	$(CONTAINER_TOOL) push ${AGENT_IMG}

# PLATFORMS defines the target platforms for the manager image be built to provide support to multiple
# architectures. (i.e. make docker-buildx IMG=myregistry/mypoperator:0.0.1). To use this option you need to:
# - be able to use docker buildx. More info: https://docs.docker.com/build/buildx/
# - be able to push the image to your registry (i.e. if you do not set a valid value via IMG=<myregistry/image:<tag>> then the export will fail)
# The Dockerfiles cross-compile on $BUILDPLATFORM, so no Dockerfile.cross rewrite or QEMU is needed.
PLATFORMS ?= linux/amd64,linux/arm64
.PHONY: docker-buildx
docker-buildx: ## Build and push docker image for the manager for cross-platform support
	- $(CONTAINER_TOOL) buildx create --name sartorproj-builder
	$(CONTAINER_TOOL) buildx use sartorproj-builder
	$(CONTAINER_TOOL) buildx build --push --platform=$(PLATFORMS) $(DOCKER_BUILD_ARGS) --tag ${IMG} -f Dockerfile . || status=$$?; \
		$(CONTAINER_TOOL) buildx rm sartorproj-builder || true; exit $${status:-0}

.PHONY: docker-buildx-server
docker-buildx-server: ## Build and push docker image for the API server for cross-platform support
	- $(CONTAINER_TOOL) buildx create --name sartorproj-builder
	$(CONTAINER_TOOL) buildx use sartorproj-builder
	$(CONTAINER_TOOL) buildx build --push --platform=$(PLATFORMS) $(DOCKER_BUILD_ARGS) --tag ${SERVER_IMG} -f Dockerfile.server . || status=$$?; \
		$(CONTAINER_TOOL) buildx rm sartorproj-builder || true; exit $${status:-0}

.PHONY: docker-buildx-agent
docker-buildx-agent: ## Build and push docker image for the agent for cross-platform support
	- $(CONTAINER_TOOL) buildx create --name sartorproj-builder
	$(CONTAINER_TOOL) buildx use sartorproj-builder
	$(CONTAINER_TOOL) buildx build --push --platform=$(PLATFORMS) $(DOCKER_BUILD_ARGS) --tag ${AGENT_IMG} -f Dockerfile.agent . || status=$$?; \
		$(CONTAINER_TOOL) buildx rm sartorproj-builder || true; exit $${status:-0}

.PHONY: build-installer
build-installer: manifests generate kustomize ## Generate a consolidated YAML with CRDs and deployment.
	mkdir -p dist
	cd config/manager && "$(KUSTOMIZE)" edit set image controller=${IMG}
	"$(KUSTOMIZE)" build config/default > dist/install.yaml

##@ Deployment

ifndef ignore-not-found
  ignore-not-found = false
endif

.PHONY: install
install: manifests kustomize ## Install CRDs into the K8s cluster specified in ~/.kube/config.
	@out="$$( "$(KUSTOMIZE)" build config/crd 2>/dev/null || true )"; \
	if [ -n "$$out" ]; then echo "$$out" | "$(KUBECTL)" apply -f -; else echo "No CRDs to install; skipping."; fi

.PHONY: uninstall
uninstall: manifests kustomize ## Uninstall CRDs from the K8s cluster specified in ~/.kube/config. Call with ignore-not-found=true to ignore resource not found errors during deletion.
	@out="$$( "$(KUSTOMIZE)" build config/crd 2>/dev/null || true )"; \
	if [ -n "$$out" ]; then echo "$$out" | "$(KUBECTL)" delete --ignore-not-found=$(ignore-not-found) -f -; else echo "No CRDs to delete; skipping."; fi

.PHONY: deploy
deploy: manifests kustomize ## Deploy controller to the K8s cluster specified in ~/.kube/config.
	cd config/manager && "$(KUSTOMIZE)" edit set image controller=${IMG}
	"$(KUSTOMIZE)" build config/default | "$(KUBECTL)" apply -f -

.PHONY: undeploy
undeploy: kustomize ## Undeploy controller from the K8s cluster specified in ~/.kube/config. Call with ignore-not-found=true to ignore resource not found errors during deletion.
	"$(KUSTOMIZE)" build config/default | "$(KUBECTL)" delete --ignore-not-found=$(ignore-not-found) -f -

##@ Dependencies

## Location to install dependencies to
LOCALBIN ?= $(shell pwd)/bin
$(LOCALBIN):
	mkdir -p "$(LOCALBIN)"

## Tool Binaries
KUBECTL ?= kubectl
KIND ?= kind
KUSTOMIZE ?= $(LOCALBIN)/kustomize
CONTROLLER_GEN ?= $(LOCALBIN)/controller-gen
ENVTEST ?= $(LOCALBIN)/setup-envtest
GOLANGCI_LINT = $(LOCALBIN)/golangci-lint
OAPI_CODEGEN ?= $(LOCALBIN)/oapi-codegen
BUF ?= $(LOCALBIN)/buf
PROTOC_GEN_GO ?= $(LOCALBIN)/protoc-gen-go
PROTOC_GEN_GO_GRPC ?= $(LOCALBIN)/protoc-gen-go-grpc

## Tool Versions
KUSTOMIZE_VERSION ?= v5.8.3
CONTROLLER_TOOLS_VERSION ?= v0.23.0
OAPI_CODEGEN_VERSION ?= v2.9.0
BUF_VERSION ?= v1.76.0
PROTOC_GEN_GO_VERSION ?= $(call gomodver,google.golang.org/protobuf)
PROTOC_GEN_GO_GRPC_VERSION ?= v1.6.2

#ENVTEST_VERSION is the version of controller-runtime release branch to fetch the envtest setup script (i.e. release-0.20)
ENVTEST_VERSION ?= $(shell v='$(call gomodver,sigs.k8s.io/controller-runtime)'; \
  [ -n "$$v" ] || { echo "Set ENVTEST_VERSION manually (controller-runtime replace has no tag)" >&2; exit 1; }; \
  printf '%s\n' "$$v" | sed -E 's/^v?([0-9]+)\.([0-9]+).*/release-\1.\2/')

#ENVTEST_K8S_VERSION is the version of Kubernetes to use for setting up ENVTEST binaries (i.e. 1.31)
ENVTEST_K8S_VERSION ?= $(shell v='$(call gomodver,k8s.io/api)'; \
  [ -n "$$v" ] || { echo "Set ENVTEST_K8S_VERSION manually (k8s.io/api replace has no tag)" >&2; exit 1; }; \
  printf '%s\n' "$$v" | sed -E 's/^v?[0-9]+\.([0-9]+).*/1.\1/')

GOLANGCI_LINT_VERSION ?= v2.16.0
.PHONY: kustomize
kustomize: $(KUSTOMIZE) ## Download kustomize locally if necessary.
$(KUSTOMIZE): $(LOCALBIN)
	$(call go-install-tool,$(KUSTOMIZE),sigs.k8s.io/kustomize/kustomize/v5,$(KUSTOMIZE_VERSION))

.PHONY: controller-gen
controller-gen: $(CONTROLLER_GEN) ## Download controller-gen locally if necessary.
$(CONTROLLER_GEN): $(LOCALBIN)
	$(call go-install-tool,$(CONTROLLER_GEN),sigs.k8s.io/controller-tools/cmd/controller-gen,$(CONTROLLER_TOOLS_VERSION))

.PHONY: oapi-codegen
oapi-codegen: $(OAPI_CODEGEN) ## Download oapi-codegen locally if necessary.
$(OAPI_CODEGEN): $(LOCALBIN)
	$(call go-install-tool,$(OAPI_CODEGEN),github.com/oapi-codegen/oapi-codegen/v2/cmd/oapi-codegen,$(OAPI_CODEGEN_VERSION))

.PHONY: buf
buf: $(BUF) ## Download buf locally if necessary.
$(BUF): $(LOCALBIN)
	$(call go-install-tool,$(BUF),github.com/bufbuild/buf/cmd/buf,$(BUF_VERSION))

.PHONY: protoc-gen-go
protoc-gen-go: $(PROTOC_GEN_GO) ## Download protoc-gen-go locally if necessary.
$(PROTOC_GEN_GO): $(LOCALBIN)
	$(call go-install-tool,$(PROTOC_GEN_GO),google.golang.org/protobuf/cmd/protoc-gen-go,$(PROTOC_GEN_GO_VERSION))

.PHONY: protoc-gen-go-grpc
protoc-gen-go-grpc: $(PROTOC_GEN_GO_GRPC) ## Download protoc-gen-go-grpc locally if necessary.
$(PROTOC_GEN_GO_GRPC): $(LOCALBIN)
	$(call go-install-tool,$(PROTOC_GEN_GO_GRPC),google.golang.org/grpc/cmd/protoc-gen-go-grpc,$(PROTOC_GEN_GO_GRPC_VERSION))

.PHONY: setup-envtest
setup-envtest: envtest ## Download the binaries required for ENVTEST in the local bin directory.
	@echo "Setting up envtest binaries for Kubernetes version $(ENVTEST_K8S_VERSION)..."
	@"$(ENVTEST)" use $(ENVTEST_K8S_VERSION) --bin-dir "$(LOCALBIN)" -p path || { \
		echo "Error: Failed to set up envtest binaries for version $(ENVTEST_K8S_VERSION)."; \
		exit 1; \
	}

.PHONY: envtest
envtest: $(ENVTEST) ## Download setup-envtest locally if necessary.
$(ENVTEST): $(LOCALBIN)
	$(call go-install-tool,$(ENVTEST),sigs.k8s.io/controller-runtime/tools/setup-envtest,$(ENVTEST_VERSION))

.PHONY: clickhouse
clickhouse: $(LOCALBIN) ## Download the ClickHouse server the metrics tests run against.
	./hack/install-clickhouse.sh "$(LOCALBIN)/clickhouse"

.PHONY: promtool
promtool: $(LOCALBIN) ## Download promtool, which some tests check PromQL with.
	./hack/install-promtool.sh "$(LOCALBIN)/promtool"

.PHONY: upstream-crds
upstream-crds: $(LOCALBIN) ## Download the operators' CRDs that the target kind presets are tested with.
	go run ./hack/crds "$(LOCALBIN)/crds"

.PHONY: update-upstream-crds
update-upstream-crds: $(LOCALBIN) ## Move hack/crds/sources.json to the newest release of each operator.
	go run ./hack/crds -update "$(LOCALBIN)/crds"

.PHONY: golangci-lint
golangci-lint: $(GOLANGCI_LINT) ## Download golangci-lint locally if necessary.
$(GOLANGCI_LINT): $(LOCALBIN)
	$(call go-install-tool,$(GOLANGCI_LINT),github.com/golangci/golangci-lint/v2/cmd/golangci-lint,$(GOLANGCI_LINT_VERSION))

# go-install-tool will 'go install' any package with custom target and name of binary, if it doesn't exist
# $1 - target path with name of binary
# $2 - package url which can be installed
# $3 - specific version of package
define go-install-tool
@[ -f "$(1)-$(3)" ] && [ "$$(readlink -- "$(1)" 2>/dev/null)" = "$(1)-$(3)" ] || { \
set -e; \
package=$(2)@$(3) ;\
echo "Downloading $${package}" ;\
rm -f "$(1)" ;\
GOTOOLCHAIN="$$(go env GOVERSION)" GOBIN="$(LOCALBIN)" go install $${package} ;\
mv "$(LOCALBIN)/$$(basename "$(1)")" "$(1)-$(3)" ;\
} ;\
ln -sf "$$(realpath "$(1)-$(3)")" "$(1)"
endef

define gomodver
$(shell go list -m -f '{{if .Replace}}{{.Replace.Version}}{{else}}{{.Version}}{{end}}' $(1) 2>/dev/null)
endef
