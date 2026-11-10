# AgentRepo 构建入口：Go 服务端 + Vite/React 前端（web/dist 由 embed 打包进二进制）
#
# 用法：
#   make            # 显示可用目标
#   make build      # 构建前端资源并编译二进制到 bin/
#   make check      # go vet + go test + Playwright 端到端测试
#   make run-hub    # 启动 Hub；管理员密码通过 AGENTREPO_ADMIN_PASSWORD 环境变量设置
#   make run-runner PAIR_TOKEN=arp_... DEVICE_NAME=laptop  # 首次配对；后续可省略配对码

ifeq ($(OS),Windows_NT)
SHELL   := sh
EXE     := .exe
else
EXE     :=
endif

GO      ?= go
NPM     ?= npm
NPX     ?= npx
PYTHON  ?= python3

# Official release host: Linux/Python 3.12+. The isolated driver pins Go/Node.
RELEASE_REF ?=
RELEASE_OUT ?= dist/release
export RELEASE_REF RELEASE_OUT

BIN_DIR ?= bin
BIN     := $(BIN_DIR)/agentrepo$(EXE)
WEB_DIR := web
PORT    ?= 7433

# 分离数据目录，允许 Hub 与 Runner 在同一台机器同时运行；work/ 已被 Git 忽略。
HUB_DATA_DIR    ?= work/hub
RUNNER_DATA_DIR ?= work/runner
HUB_URL         ?= http://127.0.0.1:$(PORT)
PAIR_TOKEN      ?=
DEVICE_NAME     ?=
# 通过环境传值，在 shell 中引用，保留路径空格和设备名中的特殊字符。
export HUB_DATA_DIR RUNNER_DATA_DIR HUB_URL PAIR_TOKEN DEVICE_NAME

.DEFAULT_GOAL := help
.PHONY: e2e-containers e2e-containers-up e2e-containers-logs e2e-containers-down release
.PHONY: help all deps web-deps web-build go-build build vet test test-race test-runner-integration e2e e2e-acceptance check fmt fmt-web run run-hub run-runner dev-web clean clean-web tests-entry tests-entry-check

help: ## 显示可用目标
	@awk 'BEGIN {FS = ":.*##"} /^[a-zA-Z0-9_-]+:.*##/ {printf "  \033[36m%-16s\033[0m %s\n", $$1, $$2}' $(MAKEFILE_LIST)

all: build ## 等同于 make build

deps: web-deps ## 安装 Go 与前端依赖
	$(GO) mod download

web-deps: ## 安装前端依赖（优先使用本地缓存）
	cd $(WEB_DIR) && $(NPM) install --prefer-offline --no-audit --no-fund

web-build: ## 构建前端到 web/dist（产物随仓库提交）
	cd $(WEB_DIR) && $(NPM) run build

go-build: ## 仅编译服务端二进制
	@mkdir -p $(BIN_DIR)
	$(GO) build -trimpath -o $(BIN) ./cmd/agentrepo

build: web-build go-build ## 构建前端并编译二进制（完整构建）

release: ## 从 RELEASE_REF（版本 tag 或完整 commit）隔离构建六平台归档；仅 Linux
	@"$(PYTHON)" scripts/release/build.py --ref "$$RELEASE_REF" --out "$$RELEASE_OUT"

vet: ## 运行 go vet
	$(GO) vet ./...

test: ## 运行 Go 单元测试
	$(GO) test ./...

test-race: ## 运行带竞态检测的 Go 测试
	$(GO) test -race ./...

test-runner-integration: ## 真实 Hub/双 Runner/PTY + fake Agent 集成测试（Windows 或支持 user/PID namespace 的 Linux）
	$(GO) test -tags=runnerintegration -count=1 -timeout=15m -v ./internal/app -run '^TestRunnerIntegration$$'

tests-entry: ## 为缺少 tests_test.go 的包生成骨架文件
	./scripts/ensure-tests-entry.sh

tests-entry-check: ## 检查每个含测试的包是否都有 tests_test.go
	./scripts/ensure-tests-entry.sh --check

e2e: ## 运行全部 Playwright 端到端测试（会自行编译测试用二进制）
	cd $(WEB_DIR) && $(NPX) playwright test

e2e-acceptance: ## 仅运行 M1.0 验收用例
	cd $(WEB_DIR) && $(NPX) playwright test tests/acceptance.spec.ts

e2e-containers: ## 宿主机 Hub + 双 Linux Runner 容器端到端测试（独立端口 17433）
	node scripts/container-e2e.mjs test

e2e-containers-up: ## 启动双容器测试环境，Hub 保持在宿主机供观察
	node scripts/container-e2e.mjs up

e2e-containers-logs: ## 查看双 Runner 容器日志
	node scripts/container-e2e.mjs logs

e2e-containers-down: ## 停止该测试环境，保留测试数据和卷
	node scripts/container-e2e.mjs down

check: vet test e2e ## 运行静态检查、单元测试与端到端测试

fmt: ## 格式化 Go 代码
	$(GO) fmt ./...

fmt-web: ## 格式化前端代码（Prettier）
	cd $(WEB_DIR) && $(NPX) prettier --write "src/**/*.{ts,tsx,css}" "tests/**/*.ts"

run: go-build ## 在 127.0.0.1 启动服务（端口由 PORT 决定，默认 7433）
	$(BIN) --port $(PORT)

run-hub: go-build ## 启动 Hub（PORT、HUB_DATA_DIR 可覆盖；密码使用 AGENTREPO_ADMIN_PASSWORD）
	@"$(BIN)" hub --port $(PORT) --data-dir "$$HUB_DATA_DIR"

run-runner: go-build ## 启动 Runner（HUB_URL、RUNNER_DATA_DIR、PAIR_TOKEN、DEVICE_NAME 可覆盖）
	@"$(BIN)" runner --hub-url "$$HUB_URL" --data-dir "$$RUNNER_DATA_DIR" --pair-token "$$PAIR_TOKEN" --device-name "$$DEVICE_NAME"

dev-web: ## 启动 Vite 开发服务器（/api 代理到 127.0.0.1:7433）
	cd $(WEB_DIR) && $(NPM) run dev

clean: ## 删除构建产物 bin/
	rm -rf $(BIN_DIR)

clean-web: ## 删除 web/dist（该目录已提交，仅在前端重建前使用）
	rm -rf $(WEB_DIR)/dist
