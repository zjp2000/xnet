GO ?= go
BIN_DIR ?= bin
GO_BUILD_FLAGS ?= -trimpath -mod=readonly
IMAGE_REPO ?= xnet
IMAGE_TAG ?= $(shell git rev-parse --short HEAD 2>/dev/null || echo dev)
export IMAGE ?= $(IMAGE_REPO):$(IMAGE_TAG)
export K8S_CONTEXT ?=
export HELM_RELEASE ?= xnet
export NAMESPACE ?= kube-system
export MASTER_INTERFACE ?= eth0
export NETWORK_POLICY ?= true
export HELM_TIMEOUT ?= 5m
export KIND ?= kind
export KIND_NODE_IMAGE ?=
export KEEP_CLUSTER ?= 0
export SUITE ?= all
export E2E_SERVER_IMAGE ?= docker.io/library/busybox:1.37.0
export E2E_CLIENT_IMAGE ?= docker.io/curlimages/curl:8.12.1
export CNI_PATH ?= /opt/cni/bin

.DEFAULT_GOAL := build
.PHONY: build clean clean-artifacts fmt vet help check-fmt check-scripts check-helm test test-race smoke check \
        test-agent test-datapath test-hooks test-policy test-integration test-e2e image push deploy uninstall

build: ## 构建 xnet 和 xnetd（BIN_DIR、GO_BUILD_FLAGS 可覆盖）
	mkdir -p "$(BIN_DIR)"
	"$(GO)" build $(GO_BUILD_FLAGS) -o "$(BIN_DIR)/xnet" ./cmd/xnet
	"$(GO)" build $(GO_BUILD_FLAGS) -o "$(BIN_DIR)/xnetd" ./cmd/xnetd

clean: ## 仅删除本地二进制
	rm -f -- "$(BIN_DIR)/xnet" "$(BIN_DIR)/xnetd"

clean-artifacts: ## 删除所有本地测试产物（测试运行期间勿用）
	rm -rf -- ./artifacts

fmt: ## 格式化 Go 源码
	gofmt -w cmd internal

vet: ## Go 静态检查
	"$(GO)" vet ./...

check-fmt: ## 检查 Go 源码格式
	@files=$$(gofmt -l cmd internal) && { [ -z "$$files" ] || { printf '请先运行 make fmt：\n%s\n' "$$files" >&2; exit 1; }; }

check-scripts: ## 检查 Shell、Python 和测试配置（需要 ShellCheck、PyYAML、jq）
	bash hack/verify-scripts.sh

check-helm: ## 验证 Chart（需要 Helm、PyYAML，不访问集群）
	bash hack/verify-helm.sh

test: ## Go 单元测试
	"$(GO)" test ./...

test-race: ## Go 单元测试和竞态检测
	"$(GO)" test -race ./...

smoke: build ## 构建并检查 CNI VERSION（需要 jq）
	@out=$$(CNI_COMMAND=VERSION "$(BIN_DIR)/xnet") && printf '%s\n' "$$out" | jq -e \
		'.supportedVersions == ["0.1.0","0.2.0","0.3.0","0.3.1","0.4.0","1.0.0"]'

check: check-fmt check-scripts test vet smoke ## 非特权检查，不修改网络或访问集群

integration = run=; if [ "$$(id -u)" -ne 0 ]; then run=sudo; fi; \
	$$run env CNI_PATH="$$CNI_PATH" XNET_BIN_DIR="$(abspath $(BIN_DIR))" "$(CURDIR)/test/integration/$(1).sh"

test-agent: build ## Agent 测试（Root；创建独立 Linux netns）
	@$(call integration,agent)

test-datapath: build ## CNI、路由、NAT 测试（Root；创建独立 Linux netns）
	@$(call integration,datapath)

test-hooks: build ## Netfilter 挂点测试（Root；创建独立 Linux netns）
	@$(call integration,hooks)

test-policy: build ## NetworkPolicy 测试（Root；创建独立 Linux netns）
	@$(call integration,policy)

test-integration: build ## 顺序执行四组集成测试（Root；创建独立 Linux netns）
	@set -e; for suite in agent datapath hooks policy; do $(call integration,$$suite); done

test-e2e: ## 创建独立 kind 集群并执行 XNet E2E 测试
	bash test/e2e/run.sh

image: ## 构建 Docker 镜像（可指定 IMAGE）
	docker build -t "$$IMAGE" .

require-image = test "$(origin IMAGE)" != file && test -n "$$IMAGE" || { printf '请显式设置 IMAGE\n' >&2; exit 1; }

push: ## 推送已构建镜像（必须指定 IMAGE，会写入镜像仓库）
	@$(require-image)
	docker push "$$IMAGE"

deploy: ## Helm 安装或升级（必须指定 IMAGE、K8S_CONTEXT，会修改集群）
	@$(require-image)
	bash hack/helm-release.sh deploy

uninstall: ## Helm 卸载（必须指定 K8S_CONTEXT；请先按文档停用，修改集群）
	bash hack/helm-release.sh uninstall

help: ## 列出可用命令
	@awk 'BEGIN {FS=":.*## "} /^[a-z0-9-]+:.*## / {printf "  %-18s %s\n", $$1, $$2}' $(MAKEFILE_LIST)
