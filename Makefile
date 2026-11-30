# Управление стендом Ledger + Gateway. Переменные читаются из .env
# (cp .env.example .env); разовое значение: make migrate-up DATABASE_URL=…
# Значения из .env важнее переменных окружения shell.
-include .env
ENV_KEYS := $(shell sed -n 's/^\([A-Za-z_][A-Za-z0-9_]*\)=.*/\1/p' .env 2>/dev/null)
export $(ENV_KEYS)

COMPOSE ?= docker compose
DATABASE_URL ?= postgres://postgres:postgres@localhost:5432/cashapp?sslmode=disable
export DATABASE_URL

MIGRATIONS_DIR := ledger/migrations
GOOSE_VERSION := v3.21.1
GOOSE_TAGS := no_clickhouse no_libsql no_mssql no_mysql no_sqlite3 no_vertica no_ydb
# Goose закреплённой версии без установки; можно заменить: make migrate-up GOOSE=goose
GOOSE ?= go run -tags='$(GOOSE_TAGS)' github.com/pressly/goose/v3/cmd/goose@$(GOOSE_VERSION)

PROTO_FILE := proto/ledger/v1/ledger.proto
PROTOC_GEN_GO_VERSION := v1.36.12
PROTOC_GEN_GO_GRPC_VERSION := v1.6.2
GO_BIN := $(or $(shell go env GOBIN),$(shell go env GOPATH)/bin)

BIN_DIR := bin

.DEFAULT_GOAL := help
.PHONY: help build test vet proto proto-tools db-up migrate-up migrate-down migrate-status \
	compose-up compose-down logs ps run-ledger run-gateway

help: ## Список целей
	@grep -E '^[a-z-]+:.*## ' $(MAKEFILE_LIST) | awk 'BEGIN {FS = ":.*## "}; {printf "  %-15s %s\n", $$1, $$2}'

build: ## Собрать бинари bin/ledger, bin/ledger-http и bin/gateway
	mkdir -p $(BIN_DIR)
	cd ledger && go build -o ../$(BIN_DIR)/ledger ./cmd/ledger
	cd ledger && go build -o ../$(BIN_DIR)/ledger-http ./cmd/ledger-http
	cd gateway && go build -o ../$(BIN_DIR)/gateway .

test: ## go test ./... в модулях ledger и gateway
	cd ledger && go test ./...
	cd gateway && go test ./...

vet: ## gofmt и go vet в обоих модулях
	@files="$$(gofmt -l .)"; if [ -n "$$files" ]; then echo "gofmt: $$files"; exit 1; fi
	cd ledger && go vet ./...
	cd gateway && go vet ./...

proto-tools: ## Установить protoc-gen-go и protoc-gen-go-grpc (protoc ставится отдельно)
	go install google.golang.org/protobuf/cmd/protoc-gen-go@$(PROTOC_GEN_GO_VERSION)
	go install google.golang.org/grpc/cmd/protoc-gen-go-grpc@$(PROTOC_GEN_GO_GRPC_VERSION)

proto: ## Сгенерировать gRPC-код из proto/ в ledger/ledger/v1 и gateway/ledger/v1
	PATH="$(GO_BIN):$$PATH" protoc -I ./proto \
		--go_out=./ledger --go_opt=paths=source_relative \
		--go-grpc_out=./ledger --go-grpc_opt=paths=source_relative \
		$(PROTO_FILE)
	PATH="$(GO_BIN):$$PATH" protoc -I ./proto \
		--go_out=./gateway --go_opt=paths=source_relative \
		--go-grpc_out=./gateway --go-grpc_opt=paths=source_relative \
		$(PROTO_FILE)

db-up: ## Поднять PostgreSQL из compose и дождаться healthcheck
	$(COMPOSE) up -d --wait db

migrate-up: db-up ## Применить миграции Goose к DATABASE_URL
	$(GOOSE) -dir $(MIGRATIONS_DIR) postgres "$(DATABASE_URL)" up
	$(GOOSE) -dir $(MIGRATIONS_DIR) postgres "$(DATABASE_URL)" status

migrate-down: db-up ## Откатить последнюю миграцию Goose в DATABASE_URL
	$(GOOSE) -dir $(MIGRATIONS_DIR) postgres "$(DATABASE_URL)" down
	$(GOOSE) -dir $(MIGRATIONS_DIR) postgres "$(DATABASE_URL)" status

migrate-status: db-up ## Показать состояние миграций
	$(GOOSE) -dir $(MIGRATIONS_DIR) postgres "$(DATABASE_URL)" status

compose-up: ## Собрать и поднять db + migrate + ledger + gateway, дождаться healthcheck
	$(COMPOSE) up -d --build --wait

compose-down: ## Остановить и удалить контейнеры (том с данными сохраняется)
	$(COMPOSE) down

logs: ## Поток логов gateway, ledger и db
	$(COMPOSE) logs -f --tail=100 gateway ledger db

ps: ## Состояние контейнеров стенда
	$(COMPOSE) ps -a

run-ledger: ## Запустить Ledger gRPC на хосте (go run, переменные из .env)
	cd ledger && go run ./cmd/ledger

run-gateway: ## Запустить Gateway на хосте (go run, переменные из .env)
	cd gateway && go run .
