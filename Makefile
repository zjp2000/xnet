GO ?= go
IMAGE ?= xnet:dev
export GO

.DEFAULT_GOAL := build
.PHONY: build test test-xnetd vet check-scripts check smoke image clean help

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
		'make image            构建镜像（IMAGE=$(IMAGE)）' \
		'make clean            仅删除本地二进制'
