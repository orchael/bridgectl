.PHONY: dev-server-start dev-server-stop dev-server-restart dev-server-status dev-server-logs dev-server-cpu-profile dev-server-goroutines dev-login dev-claude dev-codex local-claude local-codex dev-check dev-session-claude dev-session-codex build proto tools test test-telemetry-e2e test-telemetry-s3-e2e test-e2e test-e2e-live-telemetry test-e2e-unprotected test-step-ca-e2e test-cover test-cover-maintained lint clean certs dev-certs dev-setup agents-setup setup-hosts fmt smoke smoke-apt-local smoke-deb smoke-provider-runtime-user smoke-container smoke-ec2 up down reset logs up-local down-local reset-local logs-local up-collector down-collector reset-collector ps-collector logs-collector up-step-ca down-step-ca reset-step-ca logs-step-ca step-ca-health step-ca-issue-client chat-example chat-claude chat-opencode chat-codex chat-gemini chat-ca-example chat-ca-claude chat-ca-opencode chat-ca-codex chat-ca-gemini sessions-list sessions-watch sessions-attach orchestrator-claude orchestrator-opencode web-install web-dev web-build web-start docs-install docs-build docs-start build-cli test-cli-e2e test-cli-e2e-docker install-user-service check-deps setup-node

BIN_DIR := bin
GOIMPORTS_VERSION ?= v0.44.0
GOLANGCI_LINT_VERSION ?= v2.12.0
BRIDGE_CA := $(BIN_DIR)/bridge-ca
BRIDGE_CLI := $(BIN_DIR)/bridgectl
VERSION ?= $(shell git describe --tags --always --dirty 2>/dev/null || echo dev)
LDFLAGS := -ldflags "-X main.version=$(VERSION)"
GO_BUILD_FLAGS ?= -buildvcs=false
GO_BUILD_ENV = GOCACHE="$${GOCACHE:-/tmp/go-build}"
CONFIG ?= config/bridge.yaml
CHAT_TARGET ?= bridge.local:9445
CHAT_PROVIDER ?= claude
CHAT_PROJECT ?= dev
CHAT_REPO ?= /repos/penduin
CHAT_JWT_KEY ?= ../../certs/jwt-signing.key
build: proto
	@mkdir -p $(BIN_DIR)
	$(GO_BUILD_ENV) go build $(GO_BUILD_FLAGS) $(LDFLAGS) -o $(BRIDGE_CA) ./cmd/bridge-ca
	$(GO_BUILD_ENV) go build $(GO_BUILD_FLAGS) $(LDFLAGS) -o $(BRIDGE_CLI) ./cmd/bridgectl

build-cli:
	@mkdir -p $(BIN_DIR)
	$(GO_BUILD_ENV) go build $(GO_BUILD_FLAGS) $(LDFLAGS) -o $(BRIDGE_CLI) ./cmd/bridgectl

.PHONY: install-dev-wrapper uninstall-dev-wrapper test-dev-wrapper
install-dev-wrapper:
	@set -eu; dest="$${HOME:?}/.local/bin/bridgectl-dev"; src="$$(pwd -P)/scripts/bridgectl-dev"; \
		mkdir -p "$${dest%/*}"; \
		if [ "$$(readlink "$$dest" || :)" != "$$src" ]; then \
			ln -sT -- "$$src" "$$dest"; \
		fi

uninstall-dev-wrapper:
	@set -eu; dest="$${HOME:?}/.local/bin/bridgectl-dev"; \
		[ "$$(readlink "$$dest" || :)" = "$$(pwd -P)/scripts/bridgectl-dev" ] || \
			{ echo "Refusing to remove an unrelated launcher" >&2; exit 1; }; \
		unlink "$$dest"

test-dev-wrapper:
	@bash scripts/test-dev-wrapper.sh


# Repository-local development. Keep this state separate from ~/.config/bridgectl
# so a packaged/system bridgectl daemon can continue serving the desktop.
DEV_STATE_DIR ?= $(CURDIR)/.dev/bridgectl
# Preserve enrollment on subsequent starts; use the template only before login.
DEV_CONFIG ?= $(if $(wildcard $(DEV_STATE_DIR)/bridge.yaml),$(DEV_STATE_DIR)/bridge.yaml,$(CURDIR)/config/bridge-repo-dev.yaml)
DEV_LOG ?= $(CURDIR)/.dev/bridgectl-server.log
DEV_REPO ?= $(CURDIR)
DEV_BRIDGECTL = BRIDGECTL_STATE_DIR="$(DEV_STATE_DIR)" "$(CURDIR)/$(BRIDGE_CLI)"
# Opt-in debug pprof endpoint (CPU/goroutine profiling), bound to loopback
# only. Always on for the dev server since it never affects the installed
# service; see startDebugPprof in cmd/bridgectl/server.go.
DEV_PPROF_ADDR ?= 127.0.0.1:6061

dev-server-start: build
	@mkdir -p "$(DEV_STATE_DIR)" "$(dir $(DEV_LOG))"
	@if $(DEV_BRIDGECTL) server status 2>/dev/null | grep -q "Server: running"; then \
		echo "Repository-local bridgectl server is already running."; \
	else \
		echo "Starting repository-local bridgectl with isolated state: $(DEV_STATE_DIR)"; \
		echo "pprof debug endpoint: http://$(DEV_PPROF_ADDR)/debug/pprof/ (see 'make dev-server-cpu-profile')"; \
		$(LOAD_AGENTS_ENV); \
		nohup env BRIDGECTL_STATE_DIR="$(DEV_STATE_DIR)" BRIDGECTL_PPROF_ADDR="$(DEV_PPROF_ADDR)" "$(CURDIR)/$(BRIDGE_CLI)" server start --direct --config "$(DEV_CONFIG)" >"$(DEV_LOG)" 2>&1 & \
		for i in 1 2 3 4 5 6 7 8 9 10; do \
			sleep 0.2; \
			if $(DEV_BRIDGECTL) server status 2>/dev/null | grep -q "Server: running"; then exit 0; fi; \
		done; \
		echo "Repository-local server failed to start. See $(DEV_LOG)" >&2; \
		tail -n 50 "$(DEV_LOG)" >&2 || true; \
		exit 1; \
	fi

# Capture a 30s CPU profile from the running dev server and open it
# interactively. Run this while reproducing the high-CPU scenario (e.g. with
# dev-session-codex/dev-session-claude attached and active) to find the hot
# function. Add PPROF_SECONDS=N to change the sample window.
PPROF_SECONDS ?= 30
dev-server-cpu-profile:
	@echo "Sampling CPU for $(PPROF_SECONDS)s from http://$(DEV_PPROF_ADDR)/debug/pprof/profile ..."
	go tool pprof "http://$(DEV_PPROF_ADDR)/debug/pprof/profile?seconds=$(PPROF_SECONDS)"

dev-server-goroutines:
	@curl -s "http://$(DEV_PPROF_ADDR)/debug/pprof/goroutine?debug=2"

dev-server-stop: build
	@if $(DEV_BRIDGECTL) server status 2>/dev/null | grep -q "Server: running"; then \
		$(DEV_BRIDGECTL) server stop --direct; \
	else \
		echo "Repository-local bridgectl server is not running."; \
	fi

# Stop-then-start, waiting for the old process to actually exit first. A bare
# dev-server-stop followed immediately by dev-server-start can race: the old
# process may still hold the pprof port/socket for a moment after `server
# stop` returns, making the new one fail to bind. Use this after rebuilding
# with a fix you want to verify live.
dev-server-restart: build
	@$(MAKE) --no-print-directory dev-server-stop
	@for i in 1 2 3 4 5 6 7 8 9 10; do \
		$(DEV_BRIDGECTL) server status 2>/dev/null | grep -q "Server: running" || break; \
		sleep 0.3; \
	done
	@$(MAKE) --no-print-directory dev-server-start

dev-server-status: build
	@echo "Repository-local binary: $(CURDIR)/$(BRIDGE_CLI)"
	@echo "Repository-local state:  $(DEV_STATE_DIR)"
	@$(DEV_BRIDGECTL) server status
	@printf "System binary:           "; command -v bridgectl 2>/dev/null || echo "not installed"
	@if command -v bridgectl >/dev/null 2>&1; then bridgectl server status || true; fi

dev-server-logs:
	@touch "$(DEV_LOG)"
	@tail -f "$(DEV_LOG)"

# Log into Bridge against the ISOLATED dev state dir, safely. Seeds
# DEV_STATE_DIR/bridge.yaml from DEV_CONFIG first (if not already present) so
# `bridgectl login`'s config-path auto-discovery (defaultServerConfigPath in
# cmd/bridgectl/server.go) finds that file first and never falls through to
# ~/.config/bridgectl/config.yaml — the INSTALLED service's real config.
# Without this seed, login would rewrite the installed service's
# control/telemetry credential paths to point at this isolated state dir,
# breaking its reporting on its next reload or restart. See
# docs/docs/guides/debugging-high-cpu.md for the full story. Pass
# LOGIN_ARGS= (empty) to let login open a real browser instead of printing a
# code to paste in manually.
LOGIN_ARGS ?= --no-browser
# Repository-local development enrolls against the dev Bridge by default;
# production (https://bridge.orchael.com, bridgectl's own fallback) stays an
# explicit opt-in so `make dev-login` can never quietly register a throwaway
# dev installation against the real org. Precedence matches bridgeURL in
# cmd/bridgectl/bridge.go: an explicit URL or --bridge in LOGIN_ARGS wins,
# then a BRIDGECTL_BRIDGE_URL from the environment or DEV_ENV_FILE (the file is
# sourced first, so it wins over the environment), then this default. An
# explicit DEV_BRIDGE_URL overrides all of them.
# DEV_ENV_FILE, if set, is a shell file of BRIDGECTL_* variables (for example the
# enrollment key written by Bridge's machine-enrollment-key e2e spec) sourced for
# the login only.
DEV_BRIDGE_URL_DEFAULT := https://bridge.orchael.dev
# Resolved by the shell after DEV_ENV_FILE is sourced, unless DEV_BRIDGE_URL is set.
DEV_BRIDGE_URL_EXPR = $(if $(DEV_BRIDGE_URL),$(DEV_BRIDGE_URL),$${BRIDGECTL_BRIDGE_URL:-$(DEV_BRIDGE_URL_DEFAULT)})
dev-login: build
	@mkdir -p "$(DEV_STATE_DIR)"
	@if [ ! -f "$(DEV_STATE_DIR)/bridge.yaml" ]; then \
		cp "$(DEV_CONFIG)" "$(DEV_STATE_DIR)/bridge.yaml"; \
		echo "Seeded $(DEV_STATE_DIR)/bridge.yaml so login can never touch the installed service's config."; \
	fi
	$(if $(DEV_ENV_FILE),set -a; . "$(if $(filter /%,$(DEV_ENV_FILE)),,./)$(DEV_ENV_FILE)"; set +a; )BRIDGECTL_BRIDGE_URL="$(DEV_BRIDGE_URL_EXPR)" $(DEV_BRIDGECTL) login $(LOGIN_ARGS)

# Run provider CLIs directly, with a per-launch local Bridge MCP adapter.
# DEV_MCP=0 preserves the standalone escape hatch without Docker/enrollment.
DEV_MCP ?= 1
DEV_MCP_WEB_CONTAINER ?= bridge-web-1
DEV_MCP_DB_CONTAINER ?= bridge-db-1
DEV_MCP_DATABASE ?= bridge
# Keep a path containing spaces intact; make's abspath splits it into words.
DEV_MCP_STATE_DIR = $(if $(filter /%,$(DEV_STATE_DIR)),$(DEV_STATE_DIR),$(CURDIR)/$(DEV_STATE_DIR))
DEV_MCP_ENV = DEV_MCP="$(DEV_MCP)" DEV_STATE_DIR="$(DEV_MCP_STATE_DIR)" DEV_MCP_WEB_CONTAINER="$(DEV_MCP_WEB_CONTAINER)" DEV_MCP_DB_CONTAINER="$(DEV_MCP_DB_CONTAINER)" DEV_MCP_DATABASE="$(DEV_MCP_DATABASE)"
DEV_MCP_SCRIPT := $(CURDIR)/scripts/dev-bridge-mcp.mjs

.PHONY: dev-mcp dev-mcp-check test-dev-mcp
# stdout must contain only MCP messages when this target is a stdio server.
dev-mcp:
	@$(DEV_MCP_ENV) node "$(DEV_MCP_SCRIPT)" serve

dev-mcp-check:
	@$(DEV_MCP_ENV) DEV_MCP_SESSION="$(DEV_MCP_SESSION)" node "$(DEV_MCP_SCRIPT)" check

test-dev-mcp:
	pnpm exec node --test scripts/dev-bridge-mcp.test.mjs

# agents.env holds desktop agent credentials (CODEX_AUTH, CLAUDE_CODE_OAUTH_TOKEN, ...)
# in the same KEY='value' shell-sourceable format the packaged service reads.
AGENTS_ENV_FILE ?= $(HOME)/.config/bridgectl/agents.env
LOAD_AGENTS_ENV = if [ -f "$(AGENTS_ENV_FILE)" ]; then set -a; . "$(AGENTS_ENV_FILE)"; set +a; fi

# The real `codex` binary has no idea what CODEX_AUTH means; only bridgectl's
# daemon (internal/provider/codex.go) knows how to turn it into an auth.json.
# Replicate that default-home + bootstrap step here so this escape hatch reads
# the same account credentials the installed bridgectl service already uses,
# instead of silently falling back to codex's own ~/.codex default.
CODEX_HOME_DEFAULT ?= $(HOME)/.config/bridgectl/codex-home
SETUP_CODEX_HOME = \
	if [ -z "$$CODEX_HOME" ]; then export CODEX_HOME="$(CODEX_HOME_DEFAULT)"; fi; \
	if [ -n "$$CODEX_AUTH" ] && [ ! -s "$$CODEX_HOME/auth.json" ]; then \
		mkdir -p "$$CODEX_HOME" && chmod 700 "$$CODEX_HOME"; \
		umask 077 && printf '%s' "$$CODEX_AUTH" > "$$CODEX_HOME/auth.json"; \
	fi

dev-claude:
	@command -v claude >/dev/null 2>&1 || { echo "claude is not on PATH" >&2; exit 1; }
	@$(LOAD_AGENTS_ENV); \
	if [ -z "$$CLAUDE_CODE_OAUTH_TOKEN" ]; then \
		echo "CLAUDE_CODE_OAUTH_TOKEN must be set (export it, or add it to $(AGENTS_ENV_FILE))" >&2; \
		exit 1; \
	fi; \
	cd "$(DEV_REPO)" && $(DEV_MCP_ENV) node "$(DEV_MCP_SCRIPT)" claude

dev-codex:
	@command -v codex >/dev/null 2>&1 || { echo "codex is not on PATH" >&2; exit 1; }
	@$(LOAD_AGENTS_ENV); \
	if [ -z "$$CODEX_AUTH" ] && [ ! -s "$${CODEX_HOME:-$(CODEX_HOME_DEFAULT)}/auth.json" ]; then \
		echo "CODEX_AUTH must be set (export it, or add it to $(AGENTS_ENV_FILE)), unless $${CODEX_HOME:-$(CODEX_HOME_DEFAULT)}/auth.json already exists" >&2; \
		exit 1; \
	fi; \
	$(SETUP_CODEX_HOME); cd "$(DEV_REPO)" && $(DEV_MCP_ENV) node "$(DEV_MCP_SCRIPT)" codex

# local-claude/local-codex: run the real agent CLI directly off
# AGENTS_ENV_FILE, with zero Bridge dependency — no bridgectl build, no dev
# server, no Docker, no local Bridge MCP adapter. dev-claude/dev-codex always
# connect() to the Dockerized Bridge Postgres first (for the bridge_dev MCP
# session-diagnostics tool) and fail the whole launch if that lookup comes up
# empty, e.g. "No enrollment approver found in the local Bridge database" —
# even though that MCP tool has nothing to do with whether the agent CLI
# itself can run. These targets are the escape hatch for when bridgectl,
# Docker, or dev enrollment is broken but you still just want an agent.
local-claude:
	@command -v claude >/dev/null 2>&1 || { echo "claude is not on PATH" >&2; exit 1; }
	@$(LOAD_AGENTS_ENV); \
	if [ -z "$$CLAUDE_CODE_OAUTH_TOKEN" ]; then \
		echo "CLAUDE_CODE_OAUTH_TOKEN must be set (export it, or add it to $(AGENTS_ENV_FILE))" >&2; \
		exit 1; \
	fi; \
	cd "$(DEV_REPO)" && claude

local-codex:
	@command -v codex >/dev/null 2>&1 || { echo "codex is not on PATH" >&2; exit 1; }
	@$(LOAD_AGENTS_ENV); \
	if [ -z "$$CODEX_AUTH" ] && [ ! -s "$${CODEX_HOME:-$(CODEX_HOME_DEFAULT)}/auth.json" ]; then \
		echo "CODEX_AUTH must be set (export it, or add it to $(AGENTS_ENV_FILE)), unless $${CODEX_HOME:-$(CODEX_HOME_DEFAULT)}/auth.json already exists" >&2; \
		exit 1; \
	fi; \
	$(SETUP_CODEX_HOME); cd "$(DEV_REPO)" && codex

# dev-session-claude/dev-session-codex only need the pinned CLIs that the
# codex/claude provider configs in config/bridge-repo-dev.yaml point at
# (./node_modules/@openai/codex, ./node_modules/@anthropic-ai/claude-code) —
# that config intentionally runs the dev server on its own Unix socket with
# no TLS listener, so dev-certs/setup-hosts (dev-setup's other steps) are
# not required here. Checking for the CLIs directly, instead of depending
# on dev-setup, keeps dev-session-* fast and quiet on every run; without
# this check, session start would silently fail 15s later with "companion
# app-server ... never became reachable" instead of explaining that the
# agent CLIs were never installed.
dev-check:
	@if [ ! -x node_modules/.bin/claude ] || [ ! -x node_modules/.bin/codex ]; then \
		echo "AI agent CLIs not found under node_modules/.bin — run 'make dev-setup' first." >&2; \
		exit 1; \
	fi

dev-session-claude: dev-server-start dev-check
	$(DEV_BRIDGECTL) session start --provider claude "$(DEV_REPO)"

dev-session-codex: dev-server-start dev-check
	$(DEV_BRIDGECTL) session start --provider codex "$(DEV_REPO)"

.PHONY: dev-check-opencode dev-session-opencode
dev-check-opencode:
	@if [ ! -x node_modules/.bin/opencode ]; then \
		echo "OpenCode v2 is not installed in node_modules — run 'make agents-setup' first." >&2; exit 1; \
	fi
	@version="$$(node_modules/.bin/opencode --version)"; case "$$version" in 2.*|v2.*|opencode\ v2.*) ;; \
		*) echo "OpenCode v2 is required; found $$version" >&2; exit 1 ;; esac

dev-session-opencode: dev-check-opencode dev-server-start
	$(DEV_BRIDGECTL) session start --provider opencode "$(DEV_REPO)"

.PHONY: deps setup
setup:
	bash ./scripts/setup-go-path.sh
	@if ! command -v pre-commit >/dev/null 2>&1; then \
		if command -v brew >/dev/null 2>&1; then \
			HOMEBREW_NO_ASK=1 brew install pre-commit; \
		elif command -v apt-get >/dev/null 2>&1; then \
			if [ "$$(id -u)" -eq 0 ]; then \
				apt-get update && apt-get install -y pre-commit; \
			else \
				sudo apt-get update && sudo apt-get install -y pre-commit; \
			fi; \
		else \
			echo "Install pre-commit (https://pre-commit.com/#install), then rerun make setup." >&2; exit 1; \
		fi; \
	fi
	bash ./scripts/setup-git-hooks.sh

deps:
	$(MAKE) setup-node
	@command -v go >/dev/null 2>&1 || { echo "Install Go (see go.mod for the required version) before running make deps." >&2; exit 1; }
	@if ! command -v protoc >/dev/null 2>&1; then \
		if command -v brew >/dev/null 2>&1; then \
			HOMEBREW_NO_ASK=1 brew install protobuf; \
		elif command -v apt-get >/dev/null 2>&1; then \
			if [ "$$(id -u)" -eq 0 ]; then \
				apt-get update && apt-get install -y protobuf-compiler; \
			else \
				sudo apt-get update && sudo apt-get install -y protobuf-compiler; \
			fi; \
		else \
			echo "Install protoc using your system package manager, then rerun make deps." >&2; exit 1; \
		fi; \
	fi
	$(MAKE) tools
	go install golang.org/x/tools/cmd/goimports@$(GOIMPORTS_VERSION)
	go install github.com/golangci/golangci-lint/v2/cmd/golangci-lint@$(GOLANGCI_LINT_VERSION)
	$(GO_BUILD_ENV) go mod download
	@tool_bin=$$(go env GOBIN); \
	if [ -z "$$tool_bin" ]; then tool_bin=$$(go env GOPATH | cut -d: -f1)/bin; fi; \
	printf 'Development tools installed in %s. Run make setup to add it to your PATH.\n' "$$tool_bin"

tools:
	go install google.golang.org/protobuf/cmd/protoc-gen-go@$(shell go list -m -f '{{.Version}}' google.golang.org/protobuf)
	go install google.golang.org/grpc/cmd/protoc-gen-go-grpc@$(shell go list -m -f '{{.Version}}' google.golang.org/grpc/cmd/protoc-gen-go-grpc)

PROTOC_INCLUDE ?= $(shell if command -v brew >/dev/null 2>&1; then brew --prefix; else printf /usr; fi)/include
# go install puts protoc-gen-go/protoc-gen-go-grpc here; it may not be on PATH
# yet in the current shell even though `make deps` already installed them
# (e.g. PATH was only updated in ~/.bashrc after this shell started). Rather
# than making the developer source their shell, just add it to PATH for this
# one protoc invocation and only fail if that still doesn't find the plugins.
GO_TOOL_BIN = $(shell tool_bin=$$(go env GOBIN); if [ -z "$$tool_bin" ]; then tool_bin=$$(go env GOPATH | cut -d: -f1)/bin; fi; printf '%s' "$$tool_bin")
proto:
	@command -v protoc >/dev/null 2>&1 || { echo "protoc is not installed. Run 'make deps' to install it." >&2; exit 1; }
	@PATH="$(GO_TOOL_BIN):$$PATH" protoc \
		--proto_path=proto \
		--proto_path=$(PROTOC_INCLUDE) \
		--go_out=gen --go_opt=paths=source_relative \
		--go-grpc_out=gen --go-grpc_opt=paths=source_relative \
		bridge/v1/bridge.proto \
	|| { echo "proto generation failed. If protoc-gen-go or protoc-gen-go-grpc are missing, run 'make deps' to install them." >&2; exit 1; }

test:
	./scripts/test-go.sh

test-telemetry-e2e:
	./scripts/run-go-tests-isolated.sh test-telemetry-e2e-inner.sh

test-telemetry-s3-e2e:
	@./scripts/require-disposable-ci.sh
	@test -n "$${BRIDGECTL_TELEMETRY_S3_BUCKET}" || { echo "BRIDGECTL_TELEMETRY_S3_BUCKET must name an existing test bucket" >&2; exit 2; }
	GOCACHE="$${GOCACHE:-/tmp/go-build}" GOFLAGS="$${GOFLAGS:-} -buildvcs=false" go test -race -count=1 -run TestTelemetryGRPCToS3 ./e2e/telemetry

E2E_ONLY ?=

test-e2e:
	@./scripts/require-disposable-ci.sh
	@set +e; \
	E2E_ONLY=$(E2E_ONLY) ./scripts/with_env_secrets.sh docker compose -f e2e/docker-compose.yml up --build --abort-on-container-exit --exit-code-from test-client; \
	rc=$$?; \
	docker compose -f e2e/docker-compose.yml down -v; \
	exit $$rc

test-e2e-live-telemetry:
	@$(MAKE) test-e2e E2E_ONLY=telemetry

test-e2e-unprotected:
	@./scripts/require-disposable-ci.sh
	@set +e; \
	E2E_ONLY=unprotected E2E_TEST_TIMEOUT=900s E2E_UNPROTECTED_EXPECT=protected ./scripts/with_env_secrets.sh docker compose -f e2e/docker-compose.yml up --build --abort-on-container-exit --exit-code-from test-client; \
	rc=$$?; \
	docker compose -f e2e/docker-compose.yml down -v; \
	if [ $$rc -ne 0 ]; then exit $$rc; fi; \
	E2E_ONLY=unprotected E2E_TEST_TIMEOUT=900s E2E_UNPROTECTED_EXPECT=enabled ./scripts/with_env_secrets.sh docker compose -f e2e/docker-compose.yml -f e2e/docker-compose.unprotected.yml up --build --abort-on-container-exit --exit-code-from test-client; \
	rc=$$?; \
	docker compose -f e2e/docker-compose.yml -f e2e/docker-compose.unprotected.yml down -v; \
	exit $$rc

test-step-ca-e2e:
	@./scripts/require-disposable-ci.sh
	@set +e; \
	CF=e2e/step-ca/docker-compose.yml; \
	rc=0; \
	docker compose -f $$CF build && docker compose -f $$CF up -d || rc=$$?; \
	if [ $$rc -eq 0 ]; then \
		if CLIENT_ID=$$(docker compose -f $$CF ps -a -q test-client) && [ -n "$$CLIENT_ID" ]; then \
			rc=$$(docker wait "$$CLIENT_ID") || rc=$$?; \
			case "$$rc" in ''|*[!0-9]*) rc=1 ;; esac; \
		else \
			echo "ERROR: could not find test-client container" >&2; \
			rc=1; \
		fi; \
	fi; \
	docker compose -f $$CF logs --no-color test-client; \
	docker compose -f $$CF down -v; \
	exit $$rc

test-remote-mtls:
	@./scripts/require-disposable-ci.sh
	@set +e; \
	docker compose -f e2e/remote-mtls/docker-compose.yml up --build --abort-on-container-exit --exit-code-from remote-client; \
	rc=$$?; \
	echo ""; \
	echo "========================================"; \
	if [ $$rc -eq 0 ]; then \
		echo "  test-remote-mtls: PASSED"; \
	else \
		echo "  test-remote-mtls: FAILED (exit $$rc)"; \
	fi; \
	echo "========================================"; \
	docker compose -f e2e/remote-mtls/docker-compose.yml down -v; \
	exit $$rc

.PHONY: test-remote-mtls-published
test-remote-mtls-published:
	@./scripts/require-disposable-ci.sh
	@if [ -z "$$BRIDGECTL_SERVER_IMAGE" ]; then \
		echo "BRIDGECTL_SERVER_IMAGE must be set to the published image reference (e.g. ghcr.io/orchael/bridgectl@sha256:...)" >&2; \
		exit 1; \
	fi; \
	set +e; \
	CF=e2e/remote-mtls/docker-compose.yml; \
	OUT_DIR="$${RESULTS_OUT_DIR:-dist/e2e-results/remote-mtls}"; \
	mkdir -p "$$OUT_DIR"; \
	docker pull "$$BRIDGECTL_SERVER_IMAGE" || exit 1; \
	docker compose -f $$CF up --abort-on-container-exit --exit-code-from remote-client; \
	rc=$$?; \
	echo "digest=$$BRIDGECTL_SERVER_IMAGE" > "$$OUT_DIR/image.txt"; \
	docker compose -f $$CF logs --no-color > "$$OUT_DIR/compose.log" 2>&1; \
	docker compose -f $$CF cp remote-client:/results/. "$$OUT_DIR" 2>/dev/null; \
	cp_rc=$$?; \
	if [ $$rc -eq 0 ] && { [ $$cp_rc -ne 0 ] || [ ! -f "$$OUT_DIR/remote-mtls-e2e.xml" ]; }; then \
		echo "ERROR: tests reported success but JUnit results were not extracted to $$OUT_DIR" >&2; \
		rc=1; \
	fi; \
	echo ""; \
	echo "========================================"; \
	if [ $$rc -eq 0 ]; then \
		echo "  test-remote-mtls-published: PASSED (image=$$BRIDGECTL_SERVER_IMAGE)"; \
	else \
		echo "  test-remote-mtls-published: FAILED (exit $$rc, image=$$BRIDGECTL_SERVER_IMAGE)"; \
	fi; \
	echo "========================================"; \
	docker compose -f $$CF down -v; \
	exit $$rc

.PHONY: test-remote-stepca
test-remote-stepca:
	@./scripts/require-disposable-ci.sh
	@set +e; \
	CF=e2e/remote-stepca/docker-compose.yml; \
	rc=0; \
	docker compose -f $$CF build && docker compose -f $$CF up -d || rc=$$?; \
	if [ $$rc -eq 0 ]; then \
		docker compose -f $$CF logs -f remote-client & \
		LOG_PID=$$!; \
		if CLIENT_ID=$$(docker compose -f $$CF ps -a -q remote-client) && [ -n "$$CLIENT_ID" ]; then \
			rc=$$(docker wait "$$CLIENT_ID") || rc=$$?; \
			case "$$rc" in ''|*[!0-9]*) rc=1 ;; esac; \
		else \
			echo "ERROR: could not find remote-client container" >&2; \
			rc=1; \
		fi; \
		kill $$LOG_PID 2>/dev/null; wait $$LOG_PID 2>/dev/null; \
	fi; \
	echo ""; \
	echo "========================================"; \
	if [ $$rc -eq 0 ]; then \
		echo "  test-remote-stepca: PASSED"; \
	else \
		echo "  test-remote-stepca: FAILED (exit $$rc)"; \
	fi; \
	echo "========================================"; \
	docker compose -f $$CF down -v; \
	exit $$rc

.PHONY: test-remote-stepca-published
test-remote-stepca-published:
	@./scripts/require-disposable-ci.sh
	@if [ -z "$$BRIDGECTL_SERVER_IMAGE" ]; then \
		echo "BRIDGECTL_SERVER_IMAGE must be set to the published image reference (e.g. ghcr.io/orchael/bridgectl@sha256:...)" >&2; \
		exit 1; \
	fi; \
	set +e; \
	CF=e2e/remote-stepca/docker-compose.yml; \
	OUT_DIR="$${RESULTS_OUT_DIR:-dist/e2e-results/remote-stepca}"; \
	mkdir -p "$$OUT_DIR"; \
	rc=0; \
	docker pull "$$BRIDGECTL_SERVER_IMAGE" || exit 1; \
	docker compose -f $$CF up -d || rc=$$?; \
	if [ $$rc -eq 0 ]; then \
		docker compose -f $$CF logs -f remote-client & \
		LOG_PID=$$!; \
		if CLIENT_ID=$$(docker compose -f $$CF ps -a -q remote-client) && [ -n "$$CLIENT_ID" ]; then \
			rc=$$(docker wait "$$CLIENT_ID") || rc=$$?; \
			case "$$rc" in ''|*[!0-9]*) rc=1 ;; esac; \
		else \
			echo "ERROR: could not find remote-client container" >&2; \
			rc=1; \
		fi; \
		kill $$LOG_PID 2>/dev/null; wait $$LOG_PID 2>/dev/null; \
	fi; \
	echo "digest=$$BRIDGECTL_SERVER_IMAGE" > "$$OUT_DIR/image.txt"; \
	docker compose -f $$CF logs --no-color > "$$OUT_DIR/compose.log" 2>&1; \
	docker compose -f $$CF cp remote-client:/results/. "$$OUT_DIR" 2>/dev/null; \
	cp_rc=$$?; \
	if [ $$rc -eq 0 ] && { [ $$cp_rc -ne 0 ] || [ ! -f "$$OUT_DIR/remote-stepca-e2e.xml" ]; }; then \
		echo "ERROR: tests reported success but JUnit results were not extracted to $$OUT_DIR" >&2; \
		rc=1; \
	fi; \
	echo ""; \
	echo "========================================"; \
	if [ $$rc -eq 0 ]; then \
		echo "  test-remote-stepca-published: PASSED (image=$$BRIDGECTL_SERVER_IMAGE)"; \
	else \
		echo "  test-remote-stepca-published: FAILED (exit $$rc, image=$$BRIDGECTL_SERVER_IMAGE)"; \
	fi; \
	echo "========================================"; \
	docker compose -f $$CF down -v; \
	exit $$rc

test-cover:
	./scripts/test-go-coverage.sh
	go tool cover -html=coverage.out -o coverage.html

test-cover-maintained:
	./scripts/check-go-coverage.sh

lint:
	./scripts/lint-go.sh

clean:
	rm -rf $(BIN_DIR) coverage.out coverage.html

certs: build
	$(BRIDGE_CA) init --name bridgectl --out certs/

dev-certs: build
	./scripts/dev_certs.sh

dev-setup: dev-certs agents-setup setup-hosts
	@echo "Dev environment ready. Certs in certs/"

setup-hosts:
	./scripts/setup_hosts.sh

agents-setup:
	./scripts/setup_ai_agents.sh

fmt:
	gofmt -s -w $(shell find . -name '*.go' -not -path './gen/*' -not -path './node_modules/*')
	./scripts/goimports.sh -w $(shell find . -name '*.go' -not -path './gen/*' -not -path './node_modules/*')

smoke:
	./scripts/with_env_secrets.sh ./scripts/smoke.sh

smoke-apt-local:
	./scripts/smoke-apt-local.sh

smoke-deb:
	@if [ -z "$$DEB" ]; then echo "Usage: make smoke-deb DEB=<path-to-.deb> SUITE=<noble|plucky>"; exit 1; fi
	./scripts/smoke-deb-docker.sh "$$DEB" "$${SUITE:-noble}"

smoke-provider-runtime-user:
	./scripts/smoke-provider-runtime-user.sh

smoke-container:
	@if [ -z "$$IMAGE" ]; then echo "Usage: make smoke-container IMAGE=<image>"; exit 1; fi
	./scripts/smoke-container.sh "$$IMAGE"

smoke-ec2:
	./scripts/with_env_secrets.sh ./scripts/smoke-ec2.sh

define confirm_compose_reset
@printf 'Delete all containers and volumes for the $(1) Compose stack? [y/N] '; \
read -r answer; \
case "$$answer" in \
	[yY]|[yY][eE][sS]) $(2) down -v ;; \
	*) echo 'Reset cancelled.' ;; \
esac
endef

up:
	./scripts/with_env_secrets.sh docker compose up --build

down:
	docker compose down

reset:
	$(call confirm_compose_reset,default,docker compose)

logs:
	docker compose logs -f

up-local:
	docker compose -f docker-compose.yml -f docker-compose.local.yaml up --build --watch

down-local:
	docker compose -f docker-compose.yml -f docker-compose.local.yaml down

reset-local:
	$(call confirm_compose_reset,local,docker compose -f docker-compose.yml -f docker-compose.local.yaml)

logs-local:
	docker compose -f docker-compose.yml -f docker-compose.local.yaml logs -f

TELEMETRY_COMPOSE := docker compose -f telemetry/docker-compose.yml

up-collector:
	$(TELEMETRY_COMPOSE) up --build -d

down-collector:
	$(TELEMETRY_COMPOSE) down

reset-collector:
	$(call confirm_compose_reset,telemetry collector,$(TELEMETRY_COMPOSE))

ps-collector:
	$(TELEMETRY_COMPOSE) ps

logs-collector:
	$(TELEMETRY_COMPOSE) logs -f

STEP_CA_COMPOSE := docker compose -f step-ca/docker-compose.step-ca.yaml

up-step-ca:
	$(STEP_CA_COMPOSE) up --build

down-step-ca:
	$(STEP_CA_COMPOSE) down

reset-step-ca:
	$(call confirm_compose_reset,Step CA,$(STEP_CA_COMPOSE))

logs-step-ca:
	$(STEP_CA_COMPOSE) logs -f

step-ca-health:
	$(STEP_CA_COMPOSE) exec step-ca step ca health --ca-url https://localhost:9443 --root /home/step/certs/root_ca.crt

STEP_CA_CLIENT_NAME ?= dev-client

step-ca-issue-client:
	$(STEP_CA_COMPOSE) exec bridge su -s /bin/bash bridge -c 'HOME=/home/bridge bridgectl server issue-client --name $(STEP_CA_CLIENT_NAME)'

chat-example:
	./scripts/with_env_secrets.sh go run ./examples/chat \
		--provider $(CHAT_PROVIDER) \
		--project $(CHAT_PROJECT) \
		--timeout 5m \
		$(CHAT_REPO)

chat-claude: CHAT_PROVIDER=claude
chat-claude: chat-example

chat-opencode: CHAT_PROVIDER=opencode
chat-opencode: chat-example

chat-codex: CHAT_PROVIDER=codex
chat-codex: chat-example

chat-gemini: CHAT_PROVIDER=gemini
chat-gemini: chat-example

# chat-ca: connects via Step CA-issued mTLS credentials auto-discovered from ~/.config/bridgectl/certs/
CHAT_CA_REMOTE ?= macbook.tail6198c2.ts.net

chat-ca-example:
	./scripts/with_env_secrets.sh go run ./examples/chat-ca \
		--remote $(CHAT_CA_REMOTE) \
		--provider $(CHAT_PROVIDER) \
		--project $(CHAT_PROJECT) \
		--timeout 5m \
		$(CHAT_REPO)

chat-ca-claude: CHAT_PROVIDER=claude
chat-ca-claude: chat-ca-example

chat-ca-opencode: CHAT_PROVIDER=opencode
chat-ca-opencode: chat-ca-example

chat-ca-codex: CHAT_PROVIDER=codex
chat-ca-codex: chat-ca-example

chat-ca-gemini: CHAT_PROVIDER=gemini
chat-ca-gemini: chat-ca-example

# orchestrator example: LLM-driven agent orchestration on a remote machine
ORCHESTRATOR_MACHINE  ?= macbook.tail6198c2.ts.net
ORCHESTRATOR_REPO     ?= /repos/penduin
ORCHESTRATOR_TASK     ?= "Run the test suite and fix any failing tests"
ORCHESTRATOR_MODEL    ?= gpt-5.6
ORCHESTRATOR_INTERVAL ?= 15s

orchestrator-claude:
	./scripts/with_env_secrets.sh go run ./examples/orchestrator \
		--machine $(ORCHESTRATOR_MACHINE) \
		--task $(ORCHESTRATOR_TASK) \
		--provider claude \
		--project $(CHAT_PROJECT) \
		--model $(ORCHESTRATOR_MODEL) \
		--interval $(ORCHESTRATOR_INTERVAL) \
		--timeout 30m \
		$(ORCHESTRATOR_REPO)

orchestrator-opencode:
	./scripts/with_env_secrets.sh go run ./examples/orchestrator \
		--machine $(ORCHESTRATOR_MACHINE) \
		--task $(ORCHESTRATOR_TASK) \
		--provider opencode \
		--project $(CHAT_PROJECT) \
		--model $(ORCHESTRATOR_MODEL) \
		--interval $(ORCHESTRATOR_INTERVAL) \
		--timeout 30m \
		$(ORCHESTRATOR_REPO)

# sessions example: list / watch / attach subcommands
SESSIONS_REMOTE ?=

sessions-list:
	go run ./examples/sessions list $(if $(SESSIONS_REMOTE),--remote $(SESSIONS_REMOTE))

SESSIONS_WATCH_ID ?=
sessions-watch:
	@test -n "$(SESSIONS_WATCH_ID)" || (echo "usage: make sessions-watch SESSIONS_WATCH_ID=<id>"; exit 1)
	go run ./examples/sessions watch $(if $(SESSIONS_REMOTE),--remote $(SESSIONS_REMOTE)) $(SESSIONS_WATCH_ID)

SESSIONS_ATTACH_ID ?=
sessions-attach:
	@test -n "$(SESSIONS_ATTACH_ID)" || (echo "usage: make sessions-attach SESSIONS_ATTACH_ID=<id>"; exit 1)
	go run ./examples/sessions attach $(if $(SESSIONS_REMOTE),--remote $(SESSIONS_REMOTE)) $(SESSIONS_ATTACH_ID)

# web example: Go server + Vite frontend
WEB_PORT     ?= 8080
WEB_VITE_PORT ?= 5173

web-install:
	cd examples/web/ui && pnpm install

web-dev: web-install
	cd examples/web && air -- --port $(WEB_PORT) --vite-port $(WEB_VITE_PORT) &\
	cd examples/web/ui && pnpm dev

web-build: web-install
	cd examples/web/ui && pnpm build
	cd examples/web/server && go build -o ../web .

web-start: web-build
	cd examples/web && ./web --port $(WEB_PORT) --vite-port 0

docs-install:
	cd docs && pnpm install

docs-build: docs-install
	cd docs && pnpm build

docs-start: docs-install
	cd docs && pnpm start

test-cli-e2e:
	./scripts/run-go-tests-isolated.sh test-cli-e2e-inner.sh

test-cli-e2e-docker:
	./scripts/test-cli-e2e-docker.sh

install-user-service:
	@echo "Installing bridgectl user service..."
	@OS=$$(uname -s); \
	if [ "$$OS" = "Darwin" ]; then \
		mkdir -p ~/Library/LaunchAgents; \
		cp packaging/com.orchael.bridgectl.plist ~/Library/LaunchAgents/; \
		launchctl load ~/Library/LaunchAgents/com.orchael.bridgectl.plist 2>/dev/null || true; \
		echo "LaunchAgent installed. Run 'launchctl start com.orchael.bridgectl' to start now."; \
	elif [ "$$OS" = "Linux" ]; then \
		mkdir -p ~/.config/systemd/user; \
		legacy=~/.config/systemd/user/bridge.service; \
		canonical=~/.config/systemd/user/bridgectl.service; \
		legacy_conflict=0; \
		if [ -L "$$legacy" ]; then \
			legacy_target=$$(readlink "$$legacy"); \
			case "$$legacy_target" in \
				/dev/null|bridgectl.service|"$$canonical") ;; \
				*) legacy_conflict=1 ;; \
			esac; \
		elif [ -e "$$legacy" ]; then \
			legacy_conflict=1; \
		fi; \
		if [ "$$legacy_conflict" -eq 1 ]; then \
			echo "Existing user bridge.service found at $$legacy; leaving it in place."; \
			echo "After active sessions finish, preserve any custom settings, then run:"; \
			echo "  systemctl --user disable --now bridge.service"; \
			echo "  mv $$legacy $${legacy}.backup"; \
			echo "  make install-user-service"; \
			echo "  systemctl --user enable --now bridgectl.service"; \
			exit 1; \
		fi; \
		if [ -e "$$canonical" ] || [ -L "$$canonical" ]; then \
			echo "Existing user bridgectl.service found at $$canonical; leaving it in place."; \
			echo "Review its settings and EnvironmentFile before changing it; preserve custom settings in a drop-in."; \
			exit 1; \
		fi; \
		cp packaging/bridgectl.user.service "$$canonical"; \
		if [ ! -e "$$legacy" ] && [ ! -L "$$legacy" ]; then \
			ln -s bridgectl.service "$$legacy"; \
		fi; \
		systemctl --user daemon-reload; \
		echo "Run 'systemctl --user enable --now bridgectl' to start the service"; \
	else \
		echo "Unsupported OS: $$OS"; exit 1; \
	fi

check-deps:
	./scripts/check-deps.sh

setup-node:
	./scripts/setup-node.sh
