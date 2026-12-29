# Setu local development commands (Docker Compose; compatible with Colima).
.DEFAULT_GOAL := help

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
		'test-integration   Run Go integration tests against setu_test'

build:
	docker compose build

db-up:
	docker compose up -d postgres

bootstrap:
	docker compose run --rm bootstrap

migrate:
	@test -n "$(ARGS)" || { echo 'usage: make migrate ARGS="up" (or "version", "down 1", etc.)'; exit 1; }
	docker compose run --rm migrate $(ARGS)

api-up:
	docker compose up -d api

logs:
	docker compose logs -f api

ps:
	docker compose ps

stop:
	docker compose stop

down:
	docker compose down

test-db:
	docker compose exec -T postgres sh -c 'psql -U "$$POSTGRES_USER" -d postgres -v ON_ERROR_STOP=1' < scripts/create-test-db.sql

test-integration: test-db
	@test -f .env || { echo 'copy .env.example to .env first'; exit 1; }
	@set -eu; set -a; . ./.env; set +a; \
	SETU_TEST_DATABASE_URL="postgres://setu_migration:$${SETU_MIGRATION_DB_PASSWORD}@127.0.0.1:$${SETU_POSTGRES_PORT:-5432}/setu_test?sslmode=disable" \
	SETU_TEST_RUNTIME_DATABASE_URL="postgres://setu_runtime:$${SETU_RUNTIME_DB_PASSWORD}@127.0.0.1:$${SETU_POSTGRES_PORT:-5432}/setu_test?sslmode=disable" \
	go test -tags integration -count=1 ./...
