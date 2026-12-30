# Setu local development commands (Docker Compose; compatible with Colima).
.DEFAULT_GOAL := help

# Optional isolation overrides (used by CI verification; defaults keep local behavior):
#   COMPOSE_PROJECT=<name>   Compose project name (default: compose.yaml "name: setu")
#   COMPOSE_ENV_FILE=<path>  Environment file for Compose interpolation (default: .env)
COMPOSE_PROJECT ?=
COMPOSE_ENV_FILE ?=
ENV_FILE ?= $(if $(COMPOSE_ENV_FILE),$(COMPOSE_ENV_FILE),.env)
COMPOSE_PROJECT_ARG := $(if $(COMPOSE_PROJECT),-p "$(COMPOSE_PROJECT)")
COMPOSE_ENV_ARG := $(if $(COMPOSE_ENV_FILE),--env-file "$(COMPOSE_ENV_FILE)")
COMPOSE = docker compose $(COMPOSE_PROJECT_ARG) $(COMPOSE_ENV_ARG)

.PHONY: help build db-up bootstrap migrate api-up logs ps stop down test-db test-integration

help:
	@printf '%s\n' \
		'build              Build the API/migration image' \
		'db-up              Start PostgreSQL and wait for health' \
		'bootstrap          Provision local database roles (idempotent)' \
		'migrate ARGS="up"  Run explicit migration command in one-shot container' \
		'api-up             Start API container on 127.0.0.1:$${SETU_API_PORT:-8090}' \
		'logs               Follow API logs' \
		'ps                 Show Compose service status' \
		'stop               Stop containers, keep volumes' \
		'down               Remove containers/network, keep volumes' \
		'test-db            Create reusable disposable setu_test database' \
		'test-integration   Run Go integration tests against setu_test' \
		'' \
		'Optional isolation: COMPOSE_PROJECT=<name> COMPOSE_ENV_FILE=<path>'

build:
	$(COMPOSE) build

db-up:
	$(COMPOSE) up -d postgres

bootstrap:
	$(COMPOSE) run --rm bootstrap

migrate:
	@test -n "$(ARGS)" || { echo 'usage: make migrate ARGS="up" (or "version", "down 1", etc.)'; exit 1; }
	$(COMPOSE) run --rm migrate $(ARGS)

api-up:
	$(COMPOSE) up -d api

logs:
	$(COMPOSE) logs -f api

ps:
	$(COMPOSE) ps

stop:
	$(COMPOSE) stop

down:
	$(COMPOSE) down

test-db:
	$(COMPOSE) exec -T postgres sh -c 'psql -U "$$POSTGRES_USER" -d postgres -v ON_ERROR_STOP=1' < scripts/create-test-db.sql

test-integration: test-db
	@test -f "$(ENV_FILE)" || { echo 'copy .env.example to $(ENV_FILE) first'; exit 1; }
	@set -eu; set -a; . "$(ENV_FILE)"; set +a; \
	SETU_TEST_DATABASE_URL="postgres://setu_migration:$${SETU_MIGRATION_DB_PASSWORD}@127.0.0.1:$${SETU_POSTGRES_PORT:-5432}/setu_test?sslmode=disable" \
	SETU_TEST_RUNTIME_DATABASE_URL="postgres://setu_runtime:$${SETU_RUNTIME_DB_PASSWORD}@127.0.0.1:$${SETU_POSTGRES_PORT:-5432}/setu_test?sslmode=disable" \
	SETU_TEST_WORKER_DATABASE_URL="postgres://setu_worker:$${SETU_WORKER_DB_PASSWORD:-$${SETU_RUNTIME_DB_PASSWORD}-worker}@127.0.0.1:$${SETU_POSTGRES_PORT:-5432}/setu_test?sslmode=disable" \
	go test -tags integration -count=1 ./...
