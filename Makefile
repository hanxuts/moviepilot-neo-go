SHELL := /bin/zsh
APP_NAME := mp-neo
MODULE := github.com/4Nest/moviepilot-neo-go
VERSION ?= v1.0.4
BUILD_SHA := $(shell git rev-parse --short HEAD 2>/dev/null || echo dev)
BUILD_TIME := $(shell date -u +%Y-%m-%dT%H:%M:%SZ)
LDFLAGS := -s -w \
	-X '$(MODULE)/internal/config.AppVersion=$(VERSION)' \
	-X '$(MODULE)/internal/config.BuildSHA=$(BUILD_SHA)' \
	-X '$(MODULE)/internal/config.BuildTime=$(BUILD_TIME)'

.PHONY: all build build-all build-linux build-plugin-pack test test-sdk test-arch test-race clean web-build unraid-hot unraid-hot-plugins unraid-hot-full

UNRAID_HOST ?= unraid
UNRAID_CONTAINER ?= moviepilot-neo
PLUGINS_REPO_DIR ?= ../moviepilot-neo-go-plugins
GOARCH ?= amd64

all: build

build-all: build

build:
	CGO_ENABLED=0 go build -trimpath -ldflags "$(LDFLAGS)" -o bin/$(APP_NAME) ./cmd/mp-neo

build-plugin-pack:
	CGO_ENABLED=0 go build -trimpath -ldflags "$(LDFLAGS)" -o bin/mp-plugin-pack ./cmd/mp-plugin-pack

build-linux:
	CGO_ENABLED=0 GOOS=linux GOARCH=$(GOARCH) go build -trimpath -ldflags "$(LDFLAGS)" -o bin/$(APP_NAME)-linux-$(GOARCH) ./cmd/mp-neo

test-sdk:
	cd pkg/pluginsdk && CGO_ENABLED=1 go test -race -count=1 ./...

test: test-sdk
	CGO_ENABLED=0 go test ./internal/... ./cmd/...

test-arch:
	CGO_ENABLED=0 go test -v ./internal -run TestArchitecture

test-race: test-sdk
	CGO_ENABLED=1 go test -race ./internal/... ./cmd/mp-neo/...

web-build:
	cd web && pnpm install --frozen-lockfile && pnpm build

unraid-hot:
	@if [ ! -f web/dist/index.html ] || [ -n "$$(find web/src -newer web/dist/index.html -print -quit 2>/dev/null)" ]; then \
		echo "[unraid-hot] 检测到前端变更或缺少 dist，先构建 web/dist..."; \
		cd web && pnpm build; \
	fi
	$(MAKE) build-linux
	@echo "[unraid-hot] 正在流式推送 bin/$(APP_NAME)-linux-amd64 至 $(UNRAID_HOST):$(UNRAID_CONTAINER)..."
	@gzip -1 -c bin/$(APP_NAME)-linux-amd64 | ssh $(UNRAID_HOST) 'set -e; gzip -dc > /tmp/mp-neo-hot.bin && chmod 755 /tmp/mp-neo-hot.bin && docker cp /tmp/mp-neo-hot.bin $(UNRAID_CONTAINER):/app/mp-neo && rm -f /tmp/mp-neo-hot.bin && docker restart $(UNRAID_CONTAINER) >/dev/null'
	@echo "[unraid-hot] 容器已重启，等待服务就绪..."
	@for i in $$(seq 1 20); do \
		if ssh $(UNRAID_HOST) "curl -sf http://127.0.0.1:4500/api/v1/system/version >/dev/null 2>&1 || curl -sf http://127.0.0.1:4500/healthz >/dev/null 2>&1"; then \
			echo "[unraid-hot] 服务就绪（耗时 $${i}s）"; \
			exit 0; \
		fi; \
		sleep 1; \
	done; \
	ssh $(UNRAID_HOST) "docker ps --filter name=$(UNRAID_CONTAINER) --format '{{.Names}} {{.Status}}'"

unraid-hot-plugins:
	@test -d "$(PLUGINS_REPO_DIR)" || (echo "官方插件已拆离至独立仓库 $(PLUGINS_REPO_DIR)，请先检出 4Nest/moviepilot-neo-go-plugins" >&2; exit 1)
	$(MAKE) -C "$(PLUGINS_REPO_DIR)" unraid-hot-plugins
	@ssh $(UNRAID_HOST) 'docker restart $(UNRAID_CONTAINER) >/dev/null'
	@echo "[unraid-hot-plugins] 独立插件仓产物已同步并重启 $(UNRAID_CONTAINER)"

unraid-hot-full:
	cd web && pnpm build
	$(MAKE) unraid-hot-plugins
	$(MAKE) unraid-hot

clean:
	rm -rf bin/
