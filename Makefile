GO ?= go
GIT_COMMIT := $(shell git rev-parse --short HEAD 2>/dev/null)
IMAGE ?= 192.168.20.1/xnet:$(or $(GIT_COMMIT),$(error 无法获取 Git 提交号，请用 IMAGE 指定完整镜像名))
K8S_MANIFEST ?= script/kube-deploy/xnet-ipvlan.yaml
K8S_CONTEXT ?=
export GO

.DEFAULT_GOAL := build
.PHONY: build test test-xnetd vet check-scripts check smoke image push k8s-deploy clean help

build:
	./build.sh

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

check: test vet check-scripts

smoke: build
	CNI_COMMAND=VERSION ./bin/xnet

image:
	docker build -f script/image-builder/Dockerfile -t "$(IMAGE)" .

push:
	docker push "$(IMAGE)"

# shortcut: image must follow the kube-xnet container name in the manifest; use structured YAML editing if the layout changes.
k8s-deploy:
	$(MAKE) image IMAGE="$(IMAGE)"
	$(MAKE) push IMAGE="$(IMAGE)"
	@manifest=$$(awk -v image="$(IMAGE)" \
		'/^[[:space:]]+image:/ && prev ~ /^[[:space:]]*- name: kube-xnet[[:space:]]*$$/ { sub(/image:.*/, "image: \"" image "\""); found++ } \
		 { print; prev = $$0 } END { exit (found != 1) }' "$(K8S_MANIFEST)") || { \
		printf '无法更新 %s 中 kube-xnet 容器的 image\n' "$(K8S_MANIFEST)" >&2; exit 1; \
	}; \
	printf '%s\n' "$$manifest" | kubectl --context="$(K8S_CONTEXT)" apply -f -

clean:
	rm -f bin/xnet bin/xnetd

help:
	@printf '%s\n' \
		'make / make build     构建 bin/xnet 和 bin/xnetd' \
		'make test             运行 Go 测试' \
		'make test-xnetd       在独立 netns 验证 Agent 启停（仅测试 VM，需要 root）' \
		'make vet              运行 Go 静态检查' \
		'make check-scripts    检查 Shell 与 JSON 配置语法（需要 jq）' \
		'make check            运行 test、vet 和 check-scripts' \
		'make smoke            构建并检查 CNI VERSION（无需 root）' \
		'make image            构建镜像（默认标签为 Git 短提交号，可用 IMAGE 覆盖）' \
		'make push             推送已构建的镜像（与构建时使用相同的 IMAGE）' \
		'make k8s-deploy       构建并推送镜像，更新部署清单中的 image 后应用到集群' \
		'                      默认 ipvlan，可用 K8S_MANIFEST 和 K8S_CONTEXT 覆盖清单与集群' \
		'make clean            仅删除本地二进制'
