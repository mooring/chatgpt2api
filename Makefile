SHELL := /usr/bin/env bash
.DEFAULT_GOAL := build

APP_NAME := chatgpt2api
VERSION := $(shell tr -d '\r\n' < VERSION)
COMMIT := $(shell git rev-parse --short HEAD 2>/dev/null || echo "dev")
BUILD_TIME := $(shell date -u +"%Y-%m-%dT%H:%M:%SZ")

BACKEND_DIR := src/backend
WEB_DIR := src/web
EMBED_DIST_DIR := $(BACKEND_DIR)/internal/webui/dist
BIN_DIR := bin
BINARY := $(BIN_DIR)/$(APP_NAME)
DIST_DIR := dist

GO := go
BUN := bun
CGO_ENABLED := 1
LDFLAGS := -s -w \
	-X chatgpt2api/internal/config.Version=$(VERSION) \
	-X chatgpt2api/internal/config.GitCommit=$(COMMIT) \
	-X chatgpt2api/internal/config.BuildTime=$(BUILD_TIME)

PREFIX ?= /usr/local
INSTALL_BIN := $(PREFIX)/bin/$(APP_NAME)
ETC_DIR ?= /etc/$(APP_NAME)
DATA_DIR ?= /var/lib/$(APP_NAME)
LOG_DIR ?= /var/log/$(APP_NAME)
LAUNCHD_DIR ?= /Library/LaunchDaemons
LAUNCHD_PLIST := com.chatgpt2api.server.plist
SERVICE_MANAGER ?= auto

SERVICE_SED := sed \
	-e 's|/usr/local/bin/$(APP_NAME)|$(INSTALL_BIN)|g' \
	-e 's|/etc/$(APP_NAME)/.env|$(ETC_DIR)/.env|g' \
	-e 's|/var/lib/$(APP_NAME)|$(DATA_DIR)|g' \
	-e 's|/var/log/$(APP_NAME)|$(LOG_DIR)|g'

.PHONY: help tools build web backend backend-only dev-backend dev-web \
	test test-backend test-web lint tidy package clean \
	install \
	install-bin uninstall-bin install-service-account \
	install-systemd uninstall-systemd \
	install-openrc uninstall-openrc \
	install-plist uninstall-plist

help:
	@echo "$(APP_NAME) v$(VERSION) - Makefile commands:"
	@echo "  make tools              Install pinned Go & Bun toolchains via mise (mise.toml)"
	@echo "  make build              Build frontend (src/web) and embed into Go binary ($(BINARY))"
	@echo "  make web                Build frontend and sync into $(EMBED_DIST_DIR)"
	@echo "  make backend            Build Go binary (requires $(EMBED_DIST_DIR) populated)"
	@echo "  make dev-backend        Run Go backend locally (loads .env if present)"
	@echo "  make dev-web            Run Vite dev server for src/web"
	@echo "  make test               Run backend and frontend tests"
	@echo "  make test-backend       Run Go unit & integration tests"
	@echo "  make test-web           Run frontend typecheck and runtime tests"
	@echo "  make lint               Run go vet and gofmt checks"
	@echo "  make tidy               Run go mod tidy in $(BACKEND_DIR)"
	@echo "  make package            Create binary release archive under $(DIST_DIR)/"
	@echo "  make install            Auto-detect service manager, install and enable auto-start"
	@echo "  make install-systemd    Install and enable systemd service"
	@echo "  make uninstall-systemd  Uninstall systemd service"
	@echo "  make install-openrc     Install and enable OpenRC service"
	@echo "  make uninstall-openrc   Uninstall OpenRC service"
	@echo "  make install-plist      Install and enable macOS launchd plist"
	@echo "  make uninstall-plist    Uninstall macOS launchd plist"
	@echo "  make clean              Remove build artifacts"

tools:
	@command -v mise >/dev/null 2>&1 || (echo "mise is not installed. See https://mise.jdx.dev" && exit 1)
	@mise install

web:
	@set -euo pipefail; \
	cd $(WEB_DIR); \
	if [ ! -d node_modules ]; then $(BUN) install; fi; \
	$(BUN) run build
	@rm -rf $(EMBED_DIST_DIR)
	@mkdir -p $(EMBED_DIST_DIR)
	@cp -a $(WEB_DIR)/dist/. $(EMBED_DIST_DIR)/

backend:
	@mkdir -p $(BIN_DIR)
	@if [ ! -f $(EMBED_DIST_DIR)/index.html ]; then \
		mkdir -p $(EMBED_DIST_DIR); \
		printf '<!doctype html><html><head><meta charset="utf-8"><title>ChatGPT2API</title></head><body><p>Frontend assets not embedded. Run <code>make build</code> or pass <code>--web-dir</code>.</p></body></html>\n' > $(EMBED_DIST_DIR)/index.html; \
	fi
	@cd $(BACKEND_DIR) && CGO_ENABLED=$(CGO_ENABLED) $(GO) build -trimpath -ldflags "$(LDFLAGS)" -o ../../$(BINARY) ./cmd/$(APP_NAME)
	@echo "Built $(BINARY) (version=$(VERSION) commit=$(COMMIT))"

build: web backend

dev-backend:
	@cd $(BACKEND_DIR) && CGO_ENABLED=$(CGO_ENABLED) $(GO) run -ldflags "$(LDFLAGS)" ./cmd/$(APP_NAME)

dev-web:
	@cd $(WEB_DIR) && $(BUN) run dev

test-backend:
	@if [ ! -f $(EMBED_DIST_DIR)/index.html ]; then \
		mkdir -p $(EMBED_DIST_DIR); \
		printf '<!doctype html><html><body>placeholder</body></html>\n' > $(EMBED_DIST_DIR)/index.html; \
	fi
	@cd $(BACKEND_DIR) && CGO_ENABLED=$(CGO_ENABLED) $(GO) test -v -count=1 ./...

test-web:
	@cd $(WEB_DIR) && $(BUN) x tsc --noEmit && (test ! -d tests || $(BUN) run test:runtime)

test: test-backend test-web

lint:
	@cd $(BACKEND_DIR) && CGO_ENABLED=$(CGO_ENABLED) $(GO) vet ./...
	@unformatted=$$(gofmt -l $(BACKEND_DIR)); \
	if [ -n "$$unformatted" ]; then \
		echo "Unformatted Go files:"; \
		echo "$$unformatted"; \
		exit 1; \
	fi

tidy:
	@cd $(BACKEND_DIR) && $(GO) mod tidy

package: build
	@set -euo pipefail; \
	os=$$(go env GOOS); \
	arch=$$(go env GOARCH); \
	pkg_name="$(APP_NAME)-v$(VERSION)-$${os}-$${arch}"; \
	stage="$(DIST_DIR)/$${pkg_name}"; \
	rm -rf "$${stage}"; \
	mkdir -p "$${stage}/deploy"; \
	cp $(BINARY) "$${stage}/$(APP_NAME)"; \
	cp .env.example VERSION LICENSE NOTICE README.md README_EN.md "$${stage}/"; \
	cp -a deploy/. "$${stage}/deploy/"; \
	tar -C $(DIST_DIR) -czf "$(DIST_DIR)/$${pkg_name}.tar.gz" "$${pkg_name}"; \
	(cd $(DIST_DIR) && if command -v sha256sum >/dev/null 2>&1; then sha256sum "$${pkg_name}.tar.gz" > "$${pkg_name}.tar.gz.sha256"; else shasum -a 256 "$${pkg_name}.tar.gz" > "$${pkg_name}.tar.gz.sha256"; fi); \
	rm -rf "$${stage}"; \
	echo "Packaged $(DIST_DIR)/$${pkg_name}.tar.gz"

install:
	@set -euo pipefail; \
	svc="$(SERVICE_MANAGER)"; \
	if [ "$$svc" = "auto" ]; then \
		if [ "$$(uname -s)" = "Darwin" ]; then \
			svc="plist"; \
		elif command -v systemctl >/dev/null 2>&1 && [ -d /run/systemd/system ]; then \
			svc="systemd"; \
		elif command -v rc-service >/dev/null 2>&1; then \
			svc="openrc"; \
		else \
			echo "Cannot detect a supported service manager (systemd, OpenRC, launchd). Set SERVICE_MANAGER=systemd|openrc|plist." >&2; \
			exit 1; \
		fi; \
	fi; \
	echo "Using service manager: $$svc"; \
	case "$$svc" in \
		systemd) $(MAKE) --no-print-directory install-systemd ;; \
		openrc) $(MAKE) --no-print-directory install-openrc ;; \
		plist) $(MAKE) --no-print-directory install-plist ;; \
		*) echo "Unsupported service manager: $$svc (expected auto|systemd|openrc|plist)" >&2; exit 1 ;; \
	esac

install-bin:
	@test -x $(BINARY) || (echo "Binary $(BINARY) not found. Run 'make build' first." && exit 1)
	@install -d -m 0755 $(PREFIX)/bin $(ETC_DIR) $(DATA_DIR) $(LOG_DIR)
	@install -m 0755 $(BINARY) $(INSTALL_BIN)
	@if [ ! -f $(ETC_DIR)/.env ]; then \
		auth_key=$$(LC_ALL=C tr -dc 'A-Za-z0-9' </dev/urandom | head -c 32 || true); \
		{ \
			echo "CHATGPT2API_HOST=0.0.0.0"; \
			echo "CHATGPT2API_PORT=3000"; \
			echo "CHATGPT2API_AUTH_KEY=$$auth_key"; \
			echo "DATA_DIR=$(DATA_DIR)"; \
			echo "CHATGPT2API_LOG_LEVEL=info"; \
		} > $(ETC_DIR)/.env; \
		chmod 0600 $(ETC_DIR)/.env; \
		echo "Created $(ETC_DIR)/.env with a generated CHATGPT2API_AUTH_KEY (see file for admin key)."; \
	fi

uninstall-bin:
	@rm -f $(INSTALL_BIN)

install-service-account: install-bin
	@set -euo pipefail; \
	group_exists() { getent group "$$1" >/dev/null 2>&1 || grep -q "^$$1:" /etc/group; }; \
	user_exists() { id -u "$$1" >/dev/null 2>&1; }; \
	if ! group_exists $(APP_NAME); then \
		if command -v groupadd >/dev/null 2>&1; then \
			groupadd --system $(APP_NAME) 2>/dev/null || groupadd $(APP_NAME); \
		elif command -v addgroup >/dev/null 2>&1; then \
			addgroup -S $(APP_NAME); \
		else \
			echo "Cannot create group $(APP_NAME): groupadd/addgroup not found" >&2; exit 1; \
		fi; \
	fi; \
	group_exists $(APP_NAME) || { echo "Failed to create group $(APP_NAME)" >&2; exit 1; }; \
	if ! user_exists $(APP_NAME); then \
		if [ -x /usr/sbin/nologin ]; then nologin=/usr/sbin/nologin; \
		elif [ -x /sbin/nologin ]; then nologin=/sbin/nologin; \
		else nologin=/bin/false; fi; \
		if command -v useradd >/dev/null 2>&1; then \
			useradd --system --gid $(APP_NAME) --home-dir $(DATA_DIR) --shell "$$nologin" --no-create-home $(APP_NAME); \
		elif command -v adduser >/dev/null 2>&1; then \
			adduser -S -D -H -h $(DATA_DIR) -s "$$nologin" -G $(APP_NAME) $(APP_NAME); \
		else \
			echo "Cannot create user $(APP_NAME): useradd/adduser not found" >&2; exit 1; \
		fi; \
	fi; \
	user_exists $(APP_NAME) || { echo "Failed to create service user $(APP_NAME)" >&2; exit 1; }; \
	chown -R $(APP_NAME):$(APP_NAME) $(DATA_DIR) $(LOG_DIR) $(ETC_DIR)/.env; \
	chmod 0600 $(ETC_DIR)/.env; \
	echo "Service account ready: $(APP_NAME)"

install-systemd: install-service-account
	@$(SERVICE_SED) deploy/systemd/$(APP_NAME).service > /etc/systemd/system/$(APP_NAME).service
	@chmod 0644 /etc/systemd/system/$(APP_NAME).service
	@systemctl daemon-reload
	@systemctl enable $(APP_NAME)
	@systemctl restart $(APP_NAME)
	@echo "Installed and started systemd service: $(APP_NAME) (enabled at boot)"

uninstall-systemd:
	@-systemctl disable --now $(APP_NAME) 2>/dev/null || true
	@rm -f /etc/systemd/system/$(APP_NAME).service
	@-systemctl daemon-reload 2>/dev/null || true

install-openrc: install-service-account
	@$(SERVICE_SED) deploy/openrc/$(APP_NAME) > /etc/init.d/$(APP_NAME)
	@chmod 0755 /etc/init.d/$(APP_NAME)
	@rc-update add $(APP_NAME) default
	@rc-service $(APP_NAME) restart
	@echo "Installed and started OpenRC service: $(APP_NAME) (enabled at boot)"

uninstall-openrc:
	@-rc-service $(APP_NAME) stop 2>/dev/null || true
	@-rc-update del $(APP_NAME) default 2>/dev/null || true
	@rm -f /etc/init.d/$(APP_NAME)

install-plist: install-bin
	@install -d -m 0755 $(LAUNCHD_DIR)
	@$(SERVICE_SED) deploy/launchd/$(LAUNCHD_PLIST) > $(LAUNCHD_DIR)/$(LAUNCHD_PLIST)
	@chmod 0644 $(LAUNCHD_DIR)/$(LAUNCHD_PLIST)
	@-launchctl unload -w $(LAUNCHD_DIR)/$(LAUNCHD_PLIST) 2>/dev/null || true
	@launchctl load -w $(LAUNCHD_DIR)/$(LAUNCHD_PLIST)
	@echo "Installed and loaded launchd plist: $(LAUNCHD_DIR)/$(LAUNCHD_PLIST) (RunAtLoad enabled)"

uninstall-plist:
	@-launchctl unload -w $(LAUNCHD_DIR)/$(LAUNCHD_PLIST) 2>/dev/null || true
	@rm -f $(LAUNCHD_DIR)/$(LAUNCHD_PLIST)

clean:
	@rm -rf $(BIN_DIR) $(DIST_DIR) $(WEB_DIR)/dist
	@if [ -d $(EMBED_DIST_DIR) ]; then find $(EMBED_DIST_DIR) -mindepth 1 ! -name '.gitkeep' -delete; fi
