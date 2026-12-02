# ──────────────────────────────────────────
# Vars (override with make VAR=foo)
# ──────────────────────────────────────────
GO         ?= go
WEB_DIR    ?= web
BIN_DIR    ?= bin
COMPOSE    ?= docker compose
POWERSHELL ?= powershell.exe


# ──────────────────────────────────────────
# SETUP
# ──────────────────────────────────────────
.PHONY: setup-env
setup-env:
	@$(POWERSHELL) -NoProfile -NonInteractive -Command "if (-not (Test-Path -LiteralPath '.env')) { Write-Host 'Creating .env file from .env.example...'; Copy-Item -LiteralPath '.env.example' -Destination '.env'; Write-Host 'Created .env file. You may want to edit it before continuing.' }"

.PHONY: prepare
prepare: setup-env
	@echo "→ Installing frontend dependencies..."
	cd $(WEB_DIR) && npm install
	@echo "→ Downloading Go modules..."
	$(GO) mod download
	@echo "✅ All dependencies installed"
	@echo ""
	@echo "🟢 Ready for development! You can now run:"
	@echo "   make dev    # Start development servers"
	@echo "   make dev-watch # Also rebuild the Go backend on changes"
	@echo "   make prod   # Build and start production"

# ──────────────────────────────────────────
# BUILD
# ──────────────────────────────────────────
.PHONY: dev
dev: setup-env
	@echo "🟢  Dev UI + live reload → http://localhost  |  API → http://localhost:8080"
	$(COMPOSE) -f docker-compose.yml -f docker-compose.dev.yml up --build --remove-orphans

.PHONY: dev-watch
dev-watch: setup-env
	@echo "🟢  Dev UI + live reload → http://localhost  |  API + rebuilds → http://localhost:8080"
	$(COMPOSE) -f docker-compose.yml -f docker-compose.dev.yml up --build --watch --remove-orphans

.PHONY: gpudev
gpudev: setup-env
	@echo "🟢  GPU dev UI + live reload → http://localhost  |  API → http://localhost:8080"
	$(COMPOSE) -f docker-compose.yml -f docker-compose.dev.yml -f docker-compose.gpu.yml up --build --remove-orphans

.PHONY: prod
prod:
	$(COMPOSE) build app
	$(COMPOSE) up
	@echo "🟢  Production services up  |  Access → http://localhost"

.PHONY: prod-gpu
prod-gpu:
	$(COMPOSE) -f docker-compose.yml -f docker-compose.gpu.yml up --build

.PHONY: prod-pull
prod-pull:
	$(COMPOSE) -f docker-compose.yml -f docker-compose.pull.yml pull
	$(COMPOSE) -f docker-compose.yml -f docker-compose.pull.yml up
	@echo "🟢  Production services up  |  Access → http://localhost"
# ──────────────────────────────────────────
# BACK-END  (Go + pgx)
# ──────────────────────────────────────────
.PHONY: vet test
vet:
	$(GO) vet ./cmd/... ./internal/...
test:
	$(GO) test ./cmd/... ./internal/...
## -race

# ──────────────────────────────────────────
# TESTS
# ──────────────────────────────────────────
.PHONY: integration-test
integration-test:
	$(POWERSHELL) -NoProfile -NonInteractive -File scripts/test-integration.ps1 -Go "$(GO)"

# ──────────────────────────────────────────
# CLEAN
# ──────────────────────────────────────────
.PHONY: clean
clean:
	rm -rf $(BIN_DIR) $(WEB_DIR)/.svelte-kit/output
	git fetch --prune && git branch --merged | egrep -v "(^\*|main|dev)" | xargs -n 1 git branch -d
	@echo "🧹  Cleaned build artifacts"

.PHONY: clean-all
clean-all: clean
	$(COMPOSE) down -v
	@echo "🧹  Cleaned everything including Docker volumes"
