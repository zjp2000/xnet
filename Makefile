GO ?= go
IMAGE ?= 192.168.20.1/xnet:$(or $(shell git rev-parse --short HEAD 2>/dev/null),$(error 无法获取 Git 提交号，请用 IMAGE 指定完整镜像名))
K8S_MANIFEST ?= script/kube-deploy/xnet-ipvlan.yaml
K8S_CONTEXT ?=

docker-build = docker build -f script/image-builder/Dockerfile -t "$(1)" .

.DEFAULT_GOAL := build
.PHONY: build fmt check-fmt test test-xnetd vet check-scripts check-helm check smoke image push k8s-deploy k8s-uninstall clean help

build:
	GO="$(GO)" ./build.sh

fmt:
	gofmt -w cmd internal

check-fmt:
	@set -e; files=$$(gofmt -l cmd internal); \
	if [ -n "$$files" ]; then \
		printf '请先运行 make fmt：\n%s\n' "$$files" >&2; exit 1; \
	fi

test:
	"$(GO)" test ./...

test-xnetd: build
	@if [ "$$(id -u)" -eq 0 ]; then \
		./script/test/xnetd-smoke.sh; \
	else \
		sudo ./script/test/xnetd-smoke.sh; \
	fi

vet:
	"$(GO)" vet ./...

check-scripts:
	@set -e; for script in build.sh script/test/*.sh; do \
		case "$$script" in \
			*/cleanup.sh) sh -n "$$script" ;; \
			*) bash -n "$$script" ;; \
		esac; \
	done
	@for config in script/test/*.conf script/test/*.json; do \
		jq -es 'length == 1 and (.[0] | type == "object")' "$$config" >/dev/null || { \
			printf 'JSON 配置检查失败：%s\n' "$$config" >&2; exit 1; \
		}; \
	done

check-helm:
	bash script/test/helm-smoke.sh

check: check-fmt check-scripts test vet smoke

smoke: build
	CNI_COMMAND=VERSION ./bin/xnet

image:
	$(call docker-build,$(IMAGE))

push:
	docker push "$(IMAGE)"

# shortcut: image must follow the kube-xnet container name in the manifest; use structured YAML editing if the layout changes.
k8s-deploy:
	@test -n "$(strip $(K8S_CONTEXT))" || { printf '请用 K8S_CONTEXT 显式指定测试集群\n' >&2; exit 1; }
	@kubectl config get-contexts -o name -- "$(K8S_CONTEXT)" >/dev/null
	@set -e; image="$(IMAGE)"; \
	manifest=$$(awk -v image="$$image" \
		'/^[[:space:]]+image:/ && prev ~ /^[[:space:]]*- name: kube-xnet[[:space:]]*$$/ { sub(/image:.*/, "image: \"" image "\""); found++ } \
		 { print; prev = $$0 } END { exit (found != 1) }' < "$(K8S_MANIFEST)") || { \
		printf '无法更新 %s 中 kube-xnet 容器的 image\n' "$(K8S_MANIFEST)" >&2; exit 1; \
	}; \
	$(call docker-build,$$image); \
	docker push "$$image"; \
	printf '%s\n' "$$manifest" | kubectl --context="$(K8S_CONTEXT)" apply -f -

k8s-uninstall:
	@test -n "$(strip $(K8S_CONTEXT))" || { printf '请用 K8S_CONTEXT 显式指定测试集群\n' >&2; exit 1; }
	@kubectl config get-contexts -o name -- "$(K8S_CONTEXT)" >/dev/null
	kubectl --context="$(K8S_CONTEXT)" delete -f "$(K8S_MANIFEST)" --cascade=foreground --ignore-not-found

clean:
	rm -f bin/xnet bin/xnetd

help:
	@printf '%s\n' \
		'make / make build     构建 bin/xnet 和 bin/xnetd' \
		'make fmt              格式化 Go 源码' \
		'make check-fmt        检查 Go 格式，不修改源码' \
		'make test             运行 Go 测试' \
		'make test-xnetd       在独立 netns 验证 Agent 启停（仅测试 VM，需要 root）' \
		'make vet              运行 Go 静态检查' \
		'make check-scripts    检查 Shell 与 JSON 配置语法（需要 jq）' \
		'make check-helm       检查 Helm Chart 并对照原有清单（需要 Helm、kubectl，无需集群）' \
		'make check            格式、语法、Go 测试、vet 和 CNI VERSION 冒烟检查' \
		'make smoke            构建并检查 CNI VERSION（无需 root）' \
		'make image            构建镜像（默认标签为 Git 短提交号，可用 IMAGE 覆盖）' \
		'make push             推送已构建的镜像（与构建时使用相同的 IMAGE）' \
		'make k8s-deploy       构建、推送并部署镜像，必须指定 K8S_CONTEXT' \
		'                      默认 ipvlan，可用 K8S_MANIFEST 覆盖清单' \
		'make k8s-uninstall    按清单卸载 XNet，必须指定 K8S_CONTEXT' \
		'                      默认 ipvlan，可用 K8S_MANIFEST 覆盖清单' \
		'make clean            仅删除本地二进制'
