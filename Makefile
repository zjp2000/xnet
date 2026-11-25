GO ?= go
IMAGE ?= xnet:dev
export GO

.PHONY: build test vet check image clean help

build:
	./build.sh

test:
	"$(GO)" test ./...

vet:
	"$(GO)" vet ./...

check: test vet

image:
	docker build -f script/image-builder/Dockerfile -t "$(IMAGE)" .

clean:
	rm -f bin/xnet bin/xnetd

help:
	@printf '%s\n' \
		'make / make build     构建 bin/xnet 和 bin/xnetd' \
		'make test             运行 Go 测试' \
		'make vet              运行 Go 静态检查' \
		'make check            运行 test 和 vet' \
		'make image            构建镜像（IMAGE=$(IMAGE)）' \
		'make clean            删除本地二进制'
