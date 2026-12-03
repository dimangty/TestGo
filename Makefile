.DEFAULT_GOAL := test

GO ?= go
GOTOOLCHAIN ?= go1.26.0
export GOTOOLCHAIN

COMPOSE ?= docker compose --env-file .env -f deployments/docker-compose.yml

.PHONY: test test-integration docker-up docker-app docker-down migrate-up migrate-down

test:
	$(GO) test -race ./...

test-integration:
	@test -n "$$TEST_POSTGRES_URL" && test -n "$$TEST_REDIS_ADDR" || { \
		printf '%s\n' 'Set TEST_POSTGRES_URL and TEST_REDIS_ADDR for dedicated test services (see README.md).' >&2; \
		exit 1; \
	}
	$(GO) test -race -tags=integration ./...

docker-up:
	$(COMPOSE) up -d --wait postgres redis

docker-app:
	$(COMPOSE) up -d --build backend

docker-down:
	$(COMPOSE) --profile app down

migrate-up:
	$(COMPOSE) run --rm --build migrate up

migrate-down:
	$(COMPOSE) run --rm --build migrate down 1

include scripts/proto.mk
