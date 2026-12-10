# ── GoChat Makefile ────────────────────────────────────────────────────────────
IMAGE      := gochat
CONT       := gochat
PORT       := 8080
BINARY     := chat
BRIDGE_BIN := bridge/gochat-bridge

# Docker volume mounts so server-path sharing works inside the container.
#   Windows (Docker Desktop) : -v C:/:/c  (add -v D:/:/d etc. as needed)
#   Linux / Mac              : home folder, read-only, at the same path
ifeq ($(OS),Windows_NT)
VOLUMES ?= -v C:/:/c
else
VOLUMES ?= -v $(HOME):$(HOME):ro
endif

# Shared secret for peer federation. Override per-environment.
PEER_SECRET ?= changeme
# First admin's password (only used on an empty database). Empty = random,
# printed once in the container log.
ADMIN_PASSWORD ?=

.PHONY: help \
        run build \
        docker-build docker-run docker-stop docker-restart docker-logs docker-clean \
        bridge-build bridge-run bridge-docker-build \
        compose-up compose-down compose-logs compose-build \
        deploy migrate-status clean

# ── Help ───────────────────────────────────────────────────────────────────────

help: ## Show available targets
	@grep -E '^[a-zA-Z_-]+:.*?##' $(MAKEFILE_LIST) | \
	  awk 'BEGIN{FS=":.*?## "}{printf "  \033[36m%-24s\033[0m %s\n",$$1,$$2}'

# ── Native Go (requires Go ≥ 1.21) ────────────────────────────────────────────

run: ## Run chat server with `go run` (no build step)
	go run .

build: ## Compile chat server binary → ./chat
	go build -o $(BINARY) .

# ── Single-server Docker ──────────────────────────────────────────────────────

docker-build: ## Build the chat server Docker image
	docker build -t $(IMAGE) .

docker-run: ## Start a single chat container on PORT
	@docker inspect $(IMAGE) > /dev/null 2>&1 || $(MAKE) docker-build
	docker run -d --name $(CONT) -p $(PORT):8080 \
	  -e GOCHAT_PEER_SECRET=$(PEER_SECRET) \
	  -e GOCHAT_ADMIN_PASSWORD=$(ADMIN_PASSWORD) \
	  -v gochat-data:/app/data \
	  $(VOLUMES) $(IMAGE)
	@echo ""
	@echo "  GoChat → http://localhost:$(PORT)"
	@echo "  LAN    → http://<your-ip>:$(PORT)"
	@echo ""

docker-stop: ## Stop and remove the running container
	docker rm -f $(CONT) 2>/dev/null || true

docker-restart: docker-stop docker-run ## Stop, rebuild image, and start

docker-logs: ## Stream live container logs (Ctrl-C to stop)
	docker logs -f $(CONT)

docker-clean: docker-stop ## Remove container AND image
	docker rmi -f $(IMAGE) 2>/dev/null || true

# ── Bridge (peer federation) ──────────────────────────────────────────────────

bridge-build: ## Compile the bridge binary → ./bridge/gochat-bridge
	go build -o $(BRIDGE_BIN) ./bridge

bridge-run: bridge-build ## Run bridge (set GOCHAT_PEERS + GOCHAT_PEER_SECRET first)
	GOCHAT_PEER_SECRET=$(PEER_SECRET) \
	GOCHAT_PEERS=$(GOCHAT_PEERS) \
	$(BRIDGE_BIN)

bridge-docker-build: ## Build the bridge Docker image
	docker build -t gochat-bridge -f bridge/Dockerfile .

# ── Multi-server federation (docker compose) ──────────────────────────────────

compose-build: ## Build all compose images
	PEER_SECRET=$(PEER_SECRET) docker compose build

compose-up: ## Start chat1 + chat2 + bridge (full federation demo)
	PEER_SECRET=$(PEER_SECRET) docker compose up -d
	@echo ""
	@echo "  chat1 → http://localhost:8080"
	@echo "  chat2 → http://localhost:8081"
	@echo "  Users on both servers share messages and files."
	@echo ""

compose-down: ## Stop and remove all compose services
	docker compose down

compose-logs: ## Tail logs for all compose services (Ctrl-C to stop)
	docker compose logs -f

# ── Compound ──────────────────────────────────────────────────────────────────

deploy: docker-build docker-run ## Build + start single server (first-run)

migrate-status: ## Show goose migration status of ./data/gochat.db
	go run github.com/pressly/goose/v3/cmd/goose@latest -dir migrations sqlite3 data/gochat.db status

clean: docker-stop ## Remove native binary and stop Docker container
	rm -f $(BINARY) $(BINARY).exe $(BRIDGE_BIN)
