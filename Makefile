# Image URL to use all building/pushing image targets
IMG ?= controller:latest
# IMG_INIT is the helper image the operator injects into DevBox pods.
IMG_INIT ?= devbox-init:latest
# IMG_COMMIT is the streaming image builder the DevBoxCommit reconciler runs.
IMG_COMMIT ?= devbox-commit:latest
# VERSION optionally overrides the version used for CLI ldflags and Helm image tags.
VERSION ?=
# YEAR defines the year value used for substituting the YEAR placeholder in the boilerplate header.
YEAR ?= $(shell date +%Y)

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
	@$(MAKE) --no-print-directory crds-to-chart

.PHONY: crds-to-chart
crds-to-chart: ## Copy generated CRDs into the Helm chart's crds/ directory.
	mkdir -p $(HELM_CHART)/crds
	@for f in config/crd/bases/*.yaml; do \
		cp "$$f" "$(HELM_CHART)/crds/$$(basename $$f)"; \
		printf '\n# Installed once by Helm from crds/; not templated and never deleted by "helm uninstall".\n' >> "$(HELM_CHART)/crds/$$(basename $$f)"; \
	done

.PHONY: generate
generate: controller-gen ## Generate code containing DeepCopy, DeepCopyInto, and DeepCopyObject method implementations.
	"$(CONTROLLER_GEN)" object:headerFile="hack/boilerplate.go.txt",year=$(YEAR) paths="./..."

.PHONY: fmt
fmt: ## Run go fmt against code.
	go fmt ./...

.PHONY: vet
vet: ## Run go vet against code.
	go vet ./...

.PHONY: test
test: manifests generate fmt vet setup-envtest ## Run tests.
	KUBEBUILDER_ASSETS="$(shell "$(ENVTEST)" use $(ENVTEST_K8S_VERSION) --bin-dir "$(LOCALBIN)" -p path)" go test $$(go list ./... | grep -v /e2e) -coverprofile cover.out

# TODO(user): To use a different vendor for e2e tests, modify the setup under 'tests/e2e'.
# The default setup assumes Kind is pre-installed and builds/loads the Manager Docker image locally.
# kubectl kuberc is disabled by default for test isolation; enable with:
# - KUBECTL_KUBERC=true
# CertManager is installed by default; skip with:
# - CERT_MANAGER_INSTALL_SKIP=true
KIND_CLUSTER ?= devbox-test-e2e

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
	KIND=$(KIND) KIND_CLUSTER=$(KIND_CLUSTER) go test -tags=e2e ./test/e2e/ -v -ginkgo.v -timeout 30m
	$(MAKE) cleanup-test-e2e

.PHONY: test-e2e-live
test-e2e-live: ## Run non-destructive live cluster e2e tests against the active kubeconfig context (e.g. bz1-dev1).
	E2E_MODE=existing go test -tags=e2e -count=1 -v -timeout 30m ./test/e2e/ -ginkgo.v

.PHONY: test-e2e-process
test-e2e-process: setup-envtest ## Run real-binary controller restart, leader failover, and fault-injection e2e tests.
	KUBEBUILDER_ASSETS="$(shell "$(ENVTEST)" use $(ENVTEST_K8S_VERSION) --bin-dir "$(LOCALBIN)" -p path)" go test -tags=e2e -count=1 -v -timeout 15m ./test/e2e_process/ -ginkgo.v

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

.PHONY: vulncheck
# Pinned rather than @latest: the gate must fail only on real advisories, not
# because an upstream release changed what the scanner reports.
GOVULNCHECK_VERSION ?= v1.11.0
GO_MOD_VERSION := $(shell awk '/^go / {print $$2; exit}' go.mod)
vulncheck: ## Run govulncheck across all packages using the Go patch version pinned in go.mod.
	GOTOOLCHAIN=go$(GO_MOD_VERSION) go run golang.org/x/vuln/cmd/govulncheck@$(GOVULNCHECK_VERSION) ./...

##@ Build

.PHONY: build
build: manifests generate fmt vet ## Build manager binary.
	go build -trimpath -ldflags="-s -w" -o bin/manager cmd/main.go

# The init binary is always cross-compiled for the cluster: it runs inside
# user images on Linux nodes and must not carry a host libc dependency.
# GOARCH defaults to the node architecture of the target cluster.
GOARCH ?= amd64

.PHONY: build-init
build-init: ## Build the static devbox-init binary for Linux.
	CGO_ENABLED=0 GOOS=linux GOARCH=$(GOARCH) go build -trimpath -ldflags="-s -w" -o bin/devbox-init ./cmd/devbox-init

.PHONY: docker-build-init
docker-build-init: ## Build the devbox-init image (IMG_INIT).
	$(CONTAINER_TOOL) build $(if $(BASE_IMAGE),--build-arg BASE_IMAGE=$(BASE_IMAGE)) -f Dockerfile.init -t ${IMG_INIT} .

.PHONY: docker-push-init
docker-push-init: ## Push the devbox-init image.
	$(CONTAINER_TOOL) push ${IMG_INIT}

.PHONY: build-commit
build-commit: ## Build the static devbox-commit binary for Linux.
	CGO_ENABLED=0 GOOS=linux GOARCH=$(GOARCH) go build -trimpath -ldflags="-s -w" -o bin/devbox-commit ./cmd/devbox-commit

.PHONY: docker-build-commit
docker-build-commit: ## Build the devbox-commit image (IMG_COMMIT).
	$(CONTAINER_TOOL) build $(if $(BASE_IMAGE),--build-arg BASE_IMAGE=$(BASE_IMAGE)) -f Dockerfile.commit -t ${IMG_COMMIT} .

.PHONY: docker-push-commit
docker-push-commit: ## Push the devbox-commit image.
	$(CONTAINER_TOOL) push ${IMG_COMMIT}

.PHONY: build-cli
build-cli: ## Build the kubectl-devbox CLI plugin binary.
	go build -trimpath -ldflags="-s -w$(if $(VERSION), -X main.version=$(VERSION))" -o bin/kubectl-devbox ./cmd/kubectl-devbox

.PHONY: run
run: manifests generate fmt vet ## Run a controller from your host.
	go run ./cmd/main.go

# If you wish to build the manager image targeting other platforms you can use the --platform flag.
# (i.e. docker build --platform linux/arm64). However, you must enable docker buildKit for it.
# More info: https://docs.docker.com/develop/develop-images/build_enhancements/
# Override BASE_IMAGE to build from another registry, e.g.
# make docker-build IMG=<img> BASE_IMAGE=docker.io/library/golang:1.26.12
.PHONY: docker-build
docker-build: ## Build docker image with the manager.
	$(CONTAINER_TOOL) build $(if $(BASE_IMAGE),--build-arg BASE_IMAGE=$(BASE_IMAGE)) -t ${IMG} .

.PHONY: docker-push
docker-push: ## Push docker image with the manager.
	$(CONTAINER_TOOL) push ${IMG}

# PLATFORMS defines the target platforms for multi-arch images built via docker buildx.
# All three Dockerfiles already specify `FROM --platform=$BUILDPLATFORM` and cross-compile
# using TARGETOS/TARGETARCH, so no Dockerfile rewriting is needed.
# Example:
#   make docker-buildx-all IMG=ghcr.io/scclabs/devbox:<version> \
#     IMG_INIT=ghcr.io/scclabs/devbox-init:<version> \
#     IMG_COMMIT=ghcr.io/scclabs/devbox-commit:<version>
PLATFORMS ?= linux/amd64,linux/arm64
BUILDX_BUILDER ?= devbox-builder

define buildx-push
@if ! $(CONTAINER_TOOL) buildx inspect $(BUILDX_BUILDER) >/dev/null 2>&1; then \
	$(CONTAINER_TOOL) buildx create --name $(BUILDX_BUILDER) >/dev/null; \
fi
	$(CONTAINER_TOOL) buildx build --builder $(BUILDX_BUILDER) --push --platform=$(PLATFORMS) \
		$(if $(BASE_IMAGE),--build-arg BASE_IMAGE=$(BASE_IMAGE)) \
		--tag $(2) -f $(1) .
endef

.PHONY: docker-buildx
docker-buildx: ## Build and push multi-arch manager image (IMG).
	$(call buildx-push,Dockerfile,${IMG})

.PHONY: docker-buildx-init
docker-buildx-init: ## Build and push multi-arch devbox-init image (IMG_INIT).
	$(call buildx-push,Dockerfile.init,${IMG_INIT})

.PHONY: docker-buildx-commit
docker-buildx-commit: ## Build and push multi-arch devbox-commit image (IMG_COMMIT).
	$(call buildx-push,Dockerfile.commit,${IMG_COMMIT})

.PHONY: docker-buildx-all
docker-buildx-all: docker-buildx docker-buildx-init docker-buildx-commit ## Build and push multi-arch images for devbox, devbox-init, and devbox-commit.

.PHONY: build-installer
build-installer: manifests generate kustomize ## Generate a consolidated YAML with CRDs and deployment.
	mkdir -p dist
	@tmp=$$(mktemp -d) && trap 'rm -rf "$$tmp"' EXIT && \
		cp -R config "$$tmp/config" && \
		(cd "$$tmp/config/manager" && "$(KUSTOMIZE)" edit set image controller=${IMG}) && \
		"$(KUSTOMIZE)" build "$$tmp/config/default" | \
		sed "s|--devbox-init-image=devbox-init:latest|--devbox-init-image=${IMG_INIT}|g" > dist/install.yaml

##@ Helm

HELM ?= helm
HELM_RELEASE ?= devbox
HELM_NAMESPACE ?= devbox-system
HELM_CHART ?= charts/devbox
HELM_IMAGE_REPOSITORY ?= ghcr.io/scclabs/devbox

.PHONY: helm-lint
helm-lint: ## Lint the Helm chart.
	$(HELM) lint $(HELM_CHART)

.PHONY: helm-template
helm-template: ## Render the Helm chart into dist/helm.yaml.
	mkdir -p dist
	$(HELM) template $(HELM_RELEASE) $(HELM_CHART) \
		--namespace $(HELM_NAMESPACE) --include-crds > dist/helm.yaml

.PHONY: helm-install
helm-install: ## Install or upgrade the controller with Helm into the current cluster.
	$(HELM) upgrade --install $(HELM_RELEASE) $(HELM_CHART) \
		--namespace $(HELM_NAMESPACE) --create-namespace \
		--set image.repository=$(HELM_IMAGE_REPOSITORY) \
		$(if $(VERSION),--set image.tag=$(VERSION)) \
		--set init.image.repository=$(HELM_IMAGE_REPOSITORY)-init \
		$(if $(VERSION),--set init.image.tag=$(VERSION)) \
		--set commit.image.repository=$(HELM_IMAGE_REPOSITORY)-commit \
		$(if $(VERSION),--set commit.image.tag=$(VERSION)) $(HELM_EXTRA_ARGS)

.PHONY: helm-uninstall
helm-uninstall: ## Remove the Helm release from the current cluster.
	$(HELM) uninstall $(HELM_RELEASE) --namespace $(HELM_NAMESPACE) --ignore-not-found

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
	@tmp=$$(mktemp -d) && trap 'rm -rf "$$tmp"' EXIT && \
		cp -R config "$$tmp/config" && \
		(cd "$$tmp/config/manager" && "$(KUSTOMIZE)" edit set image controller=${IMG}) && \
		"$(KUSTOMIZE)" build "$$tmp/config/default" | \
		sed "s|--devbox-init-image=devbox-init:latest|--devbox-init-image=${IMG_INIT}|g" | \
		"$(KUBECTL)" apply -f -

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

## Tool Versions
KUSTOMIZE_VERSION ?= v5.8.1
CONTROLLER_TOOLS_VERSION ?= v0.22.0

#ENVTEST_VERSION is the controller-runtime tools module version for setup-envtest.
#The tools module is tagged alongside controller-runtime but does not share its
#package layout, so installing it at the controller-runtime tag fails; pin it here.
ENVTEST_VERSION ?= v0.25.2

#ENVTEST_K8S_VERSION is the version of Kubernetes to use for setting up ENVTEST binaries (i.e. 1.31)
ENVTEST_K8S_VERSION ?= $(shell v='$(call gomodver,k8s.io/api)'; \
  [ -n "$$v" ] || { echo "Set ENVTEST_K8S_VERSION manually (k8s.io/api replace has no tag)" >&2; exit 1; }; \
  printf '%s\n' "$$v" | sed -E 's/^v?[0-9]+\.([0-9]+).*/1.\1/')

GOLANGCI_LINT_VERSION ?= v2.13.1
.PHONY: kustomize
kustomize: $(KUSTOMIZE) ## Download kustomize locally if necessary.
$(KUSTOMIZE): $(LOCALBIN)
	$(call go-install-tool,$(KUSTOMIZE),sigs.k8s.io/kustomize/kustomize/v5,$(KUSTOMIZE_VERSION))

.PHONY: controller-gen
controller-gen: $(CONTROLLER_GEN) ## Download controller-gen locally if necessary.
$(CONTROLLER_GEN): $(LOCALBIN)
	$(call go-install-tool,$(CONTROLLER_GEN),sigs.k8s.io/controller-tools/cmd/controller-gen,$(CONTROLLER_TOOLS_VERSION))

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

.PHONY: golangci-lint
golangci-lint: $(GOLANGCI_LINT) ## Download golangci-lint locally if necessary.
$(GOLANGCI_LINT): $(LOCALBIN)
	$(call go-install-tool,$(GOLANGCI_LINT),github.com/golangci/golangci-lint/v2/cmd/golangci-lint,$(GOLANGCI_LINT_VERSION))
	@test -f .custom-gcl.yml && { \
		echo "Building custom golangci-lint with plugins..." && \
		$(GOLANGCI_LINT) custom --destination $(LOCALBIN) --name golangci-lint-custom && \
		mv -f $(LOCALBIN)/golangci-lint-custom $(GOLANGCI_LINT); \
	} || true

# go-install-tool will 'go install' any package with custom target and name of binary, if it doesn't exist
# $1 - target path with name of binary
# $2 - package url which can be installed
# $3 - specific version of package
define go-install-tool
@[ -f "$(1)-$(3)" ] && { [ "$$(readlink -- "$(1)" 2>/dev/null)" = "$$(basename "$(1)-$(3)")" ] || [ "$$(readlink -- "$(1)" 2>/dev/null)" = "$$(realpath "$(1)-$(3)" 2>/dev/null)" ]; } || { \
set -e; \
package=$(2)@$(3) ;\
echo "Downloading $${package}" ;\
rm -f "$(1)" ;\
GOBIN="$(LOCALBIN)" go install $${package} ;\
mv "$(LOCALBIN)/$$(basename "$(1)")" "$(1)-$(3)" ;\
} ;\
ln -sf "$$(basename "$(1)-$(3)")" "$(1)"
endef

define gomodver
$(shell go list -m -f '{{if .Replace}}{{.Replace.Version}}{{else}}{{.Version}}{{end}}' $(1) 2>/dev/null)
endef
