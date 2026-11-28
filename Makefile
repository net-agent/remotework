.PHONY: build build-all build-router test vet fmt

# Go agent / server（flex 依赖已按 go.mod 中 pin 的版本拉取，无需本地 ../flex）

# 版本信息注入（sidecar 协议：version/commit 经 -ldflags -X 写入二进制）
VERSION ?= $(shell git describe --tags --always 2>/dev/null || echo dev)
COMMIT  ?= $(shell git rev-parse --short HEAD 2>/dev/null)
LDFLAGS := -X main.version=$(VERSION) -X main.commit=$(COMMIT)

build:
	CGO_ENABLED=0 go build -ldflags "$(LDFLAGS)" -o dist/remote ./cmd

build-all:
	bash build.sh

# 路由器：ASUS RT-AX86U Pro（博通 BCM4912 / HND 平台，64 位用户态 aarch64）。
# 与 linux/arm64 通用产物同源；-s -w 去掉符号表，适合 flash 空间有限的路由器。
ROUTER ?= asus-rt-ax86u-pro
build-router:
	CGO_ENABLED=0 GOOS=linux GOARCH=arm64 go build -trimpath \
		-ldflags "$(LDFLAGS) -s -w" -o dist/remote_linux_arm64_$(ROUTER) ./cmd
	@echo "产物: dist/remote_linux_arm64_$(ROUTER)（$$(wc -c < dist/remote_linux_arm64_$(ROUTER)) 字节）"

test:
	go test ./...

vet:
	go vet ./...

fmt:
	go fmt ./...

