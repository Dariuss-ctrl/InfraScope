# InfraScope developer commands.
# Every target is a thin wrapper; docs/runbook.md lists the plain docker compose
# equivalents for machines without make.

COMPOSE       := docker compose --env-file .env -f deployments/docker-compose.yml
COMPOSE_DEBUG := $(COMPOSE) -f deployments/docker-compose.debug.yml
GO_MODULES    := apps/api apps/demo-service apps/inventory tests/pipeline
DASHBOARD     := apps/dashboard
SHOP_PSQL     := $(COMPOSE) exec -T postgres psql -U postgres -d shop -v ON_ERROR_STOP=1 -c
# Go tooling runs in pinned containers, so no local install is needed.
IN_GO_IMAGE   = docker run --rm -v "$(CURDIR):/repo" -w /repo/$(1)

RATE     ?= 20
DURATION ?= 2m
S        ?=

.DEFAULT_GOAL := help
.PHONY: help setup up up-core up-debug down reset ps logs smoke smoke-core check-app load demo-fix demo-reset demo-errors demo-errors-off demo-slow demo-slow-off demo-deploy config-check lint vulncheck test test-integration test-pipeline test-e2e fmt

help: ## List available targets
	@grep -E '^[a-zA-Z_-]+:.*## ' $(MAKEFILE_LIST) | awk 'BEGIN {FS = ":.*## "} {printf "  %-18s %s\n", $$1, $$2}'

setup: ## Create .env with generated passwords and secrets (never overwrites it)
	bash scripts/setup.sh

# Targets that need .env create it the same way, so a fresh clone never runs
# on the example's placeholder passwords.
.env:
	bash scripts/setup.sh

up: .env ## Build and start the stack, waiting until every service is healthy
	$(COMPOSE) up -d --build --wait

up-core: .env ## Start InfraScope alone, without the demo shop, to use with your own app
	@# The two entry points; Compose adds the stores and the API they depend on.
	$(COMPOSE) up -d --build --wait otel-collector dashboard

up-debug: .env ## Same as up, plus internal ports published on localhost
	$(COMPOSE_DEBUG) up -d --build --wait

down: ## Stop the stack and keep its data
	$(COMPOSE) down

reset: ## Stop the stack and delete all data volumes
	$(COMPOSE) down -v --remove-orphans

ps: ## Show container status and health
	$(COMPOSE) ps

logs: ## Follow logs for all services, or one with S=<service>
	$(COMPOSE) logs -f --tail=200 $(S)

smoke: ## Check a running stack end to end
	bash scripts/smoke.sh

smoke-core: ## Check a stack started with up-core
	bash scripts/smoke.sh --core

check-app: ## Check that your own app's telemetry arrives: S=<its OTEL_SERVICE_NAME>
	@test -n "$(S)" || { echo "usage: make check-app S=checkout"; exit 2; }
	@bash scripts/check-app.sh "$(S)"

load: .env ## Run the k6 workload against the running stack (RATE=20 DURATION=2m)
	@# --no-deps: never (re)start the system under test from the load generator.
	$(COMPOSE) --profile load run --rm --no-deps -e RATE=$(RATE) -e DURATION=$(DURATION) k6

demo-fix: ## Scenario S1: add the missing index on orders.customer_email
	$(SHOP_PSQL) "CREATE INDEX CONCURRENTLY IF NOT EXISTS orders_customer_email_idx ON orders (customer_email)"

demo-reset: ## Scenario S1: drop the index again (the "bad deploy")
	$(SHOP_PSQL) "DROP INDEX CONCURRENTLY IF EXISTS orders_customer_email_idx"

demo-errors: ## Scenario S2: ERROR_RATE=0.2 of POST /orders fail with a logged exception
	$(COMPOSE) exec -T demo-service /usr/local/bin/demo-service fault error_rate=$(or $(ERROR_RATE),0.2)

demo-errors-off: ## Scenario S2: orders stop failing
	$(COMPOSE) exec -T demo-service /usr/local/bin/demo-service fault off

demo-slow: ## Scenario S3: inventory answers LATENCY=2s late, past the order timeout (500ms)
	$(COMPOSE) exec -T inventory /usr/local/bin/inventory fault latency=$(or $(LATENCY),2s)

demo-slow-off: ## Scenario S3: inventory answers at full speed again
	$(COMPOSE) exec -T inventory /usr/local/bin/inventory fault off

demo-deploy: .env ## DeployRadar: deploy demo-service V=<version> [ERROR_RATE=0-1] and report it by webhook
	@test -n "$(V)" || { echo "usage: make demo-deploy V=v2 ERROR_RATE=0.2"; exit 2; }
	bash scripts/deploy-demo.sh "$(V)" "$(or $(ERROR_RATE),0)"

config-check: .env ## Validate the Compose configuration
	$(COMPOSE) config --quiet

lint: ## Static checks for Go and the dashboard
	@for m in $(GO_MODULES); do \
		echo "== $$m"; \
		unformatted=$$(gofmt -l $$m); \
		if [ -n "$$unformatted" ]; then echo "gofmt needed:"; echo "$$unformatted"; exit 1; fi; \
		(cd $$m && go vet ./...) || exit 1; \
		$(call IN_GO_IMAGE,$$m) golangci/golangci-lint:v2.15.0 golangci-lint run ./... || exit 1; \
	done
	cd $(DASHBOARD) && npm run lint && npm run typecheck

vulncheck: ## Known-vulnerability scan of every Go module (govulncheck)
	@for m in $(GO_MODULES); do \
		echo "== $$m"; \
		$(call IN_GO_IMAGE,$$m) golang:1.27.3-alpine go run golang.org/x/vuln/cmd/govulncheck@v1.9.0 ./... || exit 1; \
	done

test: ## Unit tests for Go and the dashboard
	@for m in $(GO_MODULES); do echo "== $$m"; (cd $$m && go test ./...) || exit 1; done
	cd $(DASHBOARD) && npm test

test-integration: ## API tests against disposable PostgreSQL, ClickHouse and Prometheus containers
	cd apps/api && go test -tags integration -count=1 -p 1 ./...

test-pipeline: .env ## End-to-end telemetry test through the API; needs a running stack (make up)
	set -a && . ./.env && set +a && cd tests/pipeline && INFRASCOPE_PIPELINE=1 go test -count=1 -v ./...

test-e2e: .env ## Browser journeys (Playwright); needs a running stack (make up)
	cd tests/e2e && (test -d node_modules || npm ci --no-audit --no-fund) && \
		{ [ -n "$$E2E_BROWSER_CHANNEL" ] || npx playwright install chromium; } && \
		set -a && . ../../.env && set +a && npx playwright test

fmt: ## Format Go code
	gofmt -w $(GO_MODULES)
