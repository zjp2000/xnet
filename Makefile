GO ?= go
BIN_DIR ?= bin
GO_BUILD_FLAGS ?= -trimpath -mod=readonly
IMAGE_REPO ?= xnet
IMAGE_TAG ?= $(shell git rev-parse --short HEAD 2>/dev/null || echo dev)
export IMAGE ?= $(IMAGE_REPO):$(IMAGE_TAG)
RACE ?= 0

.DEFAULT_GOAL := build
.PHONY: build clean clean-artifacts fmt vet help check-fmt check-scripts check-helm test test-race smoke check \
        test-integration test-e2e image push deploy uninstall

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

check-fmt:
	@files=$$(gofmt -l cmd internal) && { [ -z "$$files" ] || { printf '请先运行 make fmt：\n%s\n' "$$files" >&2; exit 1; }; }

check-scripts:
	bash hack/verify-scripts.sh
	bash hack/test-artifact-lifecycle.sh

check-helm:
	bash hack/verify-helm.sh

test: ## Go 单元测试
	"$(GO)" test ./...

test-race: ## Go 单元测试和竞态检测
	"$(GO)" test -race ./...

smoke: build
	@out=$$(CNI_COMMAND=VERSION "$(BIN_DIR)/xnet") && printf '%s\n' "$$out" | jq -e \
		'.supportedVersions == ["0.1.0","0.2.0","0.3.0","0.3.1","0.4.0","1.0.0"]'

ifeq ($(RACE),0)
CHECK_TEST := test
else ifeq ($(RACE),1)
CHECK_TEST := test-race
else ifneq ($(filter check,$(MAKECMDGOALS)),)
$(error RACE 必须为 0 或 1)
endif

check: check-fmt check-scripts check-helm vet $(CHECK_TEST) smoke ## 非特权综合检查（RACE=1 启用竞态检测）

test-integration: build ## 顺序执行 Linux netns 测试（可指定 SUITE）
	XNET_BIN_DIR="$(abspath $(BIN_DIR))" bash test/integration/run.sh

test-e2e: ## 创建独立 kind 集群并执行 E2E 测试（可指定 SUITE）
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

uninstall: ## 仅 Helm 卸载（需 K8S_CONTEXT；按文档停用后，仍须逐节点清理路由和策略）
	bash hack/helm-release.sh uninstall

help: ## 列出可用命令
	@awk 'BEGIN {FS=":.*## "} /^[a-z0-9-]+:.*## / {printf "  %-18s %s\n", $$1, $$2}' $(MAKEFILE_LIST)
