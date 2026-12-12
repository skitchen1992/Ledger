# Управление стендом Ledger + Auth + Gateway. Переменные читаются из .env
# (cp .env.example .env); разовое значение: make migrate-up DATABASE_URL=…
# Значения из .env важнее переменных окружения shell.
-include .env
ENV_KEYS := $(shell sed -n 's/^\([A-Za-z_][A-Za-z0-9_]*\)=.*/\1/p' .env 2>/dev/null)
export $(ENV_KEYS)

COMPOSE ?= docker compose
DATABASE_URL ?= postgres://postgres:postgres@localhost:5432/cashapp?sslmode=disable
export DATABASE_URL

MIGRATIONS_DIR := ledger/migrations
AUTH_MIGRATIONS_DIR := auth/migrations
# Своя таблица версий Auth: goose_db_version в той же БД принадлежит Ledger.
AUTH_GOOSE_TABLE := auth_goose_db_version
GOOSE_VERSION := v3.21.1
GOOSE_TAGS := no_clickhouse no_libsql no_mssql no_mysql no_sqlite3 no_vertica no_ydb
# Goose закреплённой версии без установки; можно заменить: make migrate-up GOOSE=goose
GOOSE ?= go run -tags='$(GOOSE_TAGS)' github.com/pressly/goose/v3/cmd/goose@$(GOOSE_VERSION)

LEDGER_PROTO := proto/ledger/v1/ledger.proto
AUTH_PROTO := proto/auth/v1/auth.proto
PROTOC_GEN_GO_VERSION := v1.36.12
PROTOC_GEN_GO_GRPC_VERSION := v1.6.2
GO_BIN := $(or $(shell go env GOBIN),$(shell go env GOPATH)/bin)

BIN_DIR := bin

.DEFAULT_GOAL := help
.PHONY: help build test vet proto proto-tools db-up migrate-up migrate-down migrate-down-auth \
	migrate-status compose-up compose-down logs ps run-ledger run-auth run-gateway

help: ## Список целей
	@grep -E '^[a-z-]+:.*## ' $(MAKEFILE_LIST) | awk 'BEGIN {FS = ":.*## "}; {printf "  %-15s %s\n", $$1, $$2}'

build: ## Собрать бинари bin/ledger, bin/ledger-http, bin/auth и bin/gateway
	mkdir -p $(BIN_DIR)
	cd ledger && go build -o ../$(BIN_DIR)/ledger ./cmd/ledger
	cd ledger && go build -o ../$(BIN_DIR)/ledger-http ./cmd/ledger-http
	cd auth && go build -o ../$(BIN_DIR)/auth ./cmd/auth
	cd gateway && go build -o ../$(BIN_DIR)/gateway .

test: ## go test ./... в модулях ledger, auth и gateway
	cd ledger && go test ./...
	cd auth && go test ./...
	cd gateway && go test ./...

vet: ## gofmt и go vet во всех модулях
	@files="$$(gofmt -l .)"; if [ -n "$$files" ]; then echo "gofmt: $$files"; exit 1; fi
	cd ledger && go vet ./...
	cd auth && go vet ./...
	cd gateway && go vet ./...

proto-tools: ## Установить protoc-gen-go и protoc-gen-go-grpc (protoc ставится отдельно)
	go install google.golang.org/protobuf/cmd/protoc-gen-go@$(PROTOC_GEN_GO_VERSION)
	go install google.golang.org/grpc/cmd/protoc-gen-go-grpc@$(PROTOC_GEN_GO_GRPC_VERSION)

proto: ## Сгенерировать gRPC-код: ledger.proto в ledger/ и gateway/, auth.proto в auth/ и gateway/
	PATH="$(GO_BIN):$$PATH" protoc -I ./proto \
		--go_out=./ledger --go_opt=paths=source_relative \
		--go-grpc_out=./ledger --go-grpc_opt=paths=source_relative \
		$(LEDGER_PROTO)
	PATH="$(GO_BIN):$$PATH" protoc -I ./proto \
		--go_out=./auth --go_opt=paths=source_relative \
		--go-grpc_out=./auth --go-grpc_opt=paths=source_relative \
		$(AUTH_PROTO)
	PATH="$(GO_BIN):$$PATH" protoc -I ./proto \
		--go_out=./gateway --go_opt=paths=source_relative \
		--go-grpc_out=./gateway --go-grpc_opt=paths=source_relative \
		$(LEDGER_PROTO) $(AUTH_PROTO)

db-up: ## Поднять PostgreSQL и Redis из compose и дождаться healthcheck
	$(COMPOSE) up -d --wait db redis

migrate-up: db-up ## Применить миграции Goose Ledger и Auth к DATABASE_URL
	$(GOOSE) -dir $(MIGRATIONS_DIR) postgres "$(DATABASE_URL)" up
	$(GOOSE) -table $(AUTH_GOOSE_TABLE) -dir $(AUTH_MIGRATIONS_DIR) postgres "$(DATABASE_URL)" up
	$(GOOSE) -dir $(MIGRATIONS_DIR) postgres "$(DATABASE_URL)" status
	$(GOOSE) -table $(AUTH_GOOSE_TABLE) -dir $(AUTH_MIGRATIONS_DIR) postgres "$(DATABASE_URL)" status

migrate-down: db-up ## Откатить последнюю миграцию Goose Ledger в DATABASE_URL
	$(GOOSE) -dir $(MIGRATIONS_DIR) postgres "$(DATABASE_URL)" down
	$(GOOSE) -dir $(MIGRATIONS_DIR) postgres "$(DATABASE_URL)" status

migrate-down-auth: db-up ## Откатить последнюю миграцию Goose Auth (удаляет учётные записи)
	$(GOOSE) -table $(AUTH_GOOSE_TABLE) -dir $(AUTH_MIGRATIONS_DIR) postgres "$(DATABASE_URL)" down
	$(GOOSE) -table $(AUTH_GOOSE_TABLE) -dir $(AUTH_MIGRATIONS_DIR) postgres "$(DATABASE_URL)" status

migrate-status: db-up ## Показать состояние миграций Ledger и Auth
	$(GOOSE) -dir $(MIGRATIONS_DIR) postgres "$(DATABASE_URL)" status
	$(GOOSE) -table $(AUTH_GOOSE_TABLE) -dir $(AUTH_MIGRATIONS_DIR) postgres "$(DATABASE_URL)" status

compose-up: ## Собрать и поднять db + redis + миграции + ledger + auth + gateway, дождаться healthcheck
	$(COMPOSE) up -d --build --wait

compose-down: ## Остановить и удалить контейнеры (том с данными сохраняется)
	$(COMPOSE) down

logs: ## Поток логов gateway, ledger, auth, db и redis
	$(COMPOSE) logs -f --tail=100 gateway ledger auth db redis

ps: ## Состояние контейнеров стенда
	$(COMPOSE) ps -a

run-ledger: ## Запустить Ledger gRPC на хосте (go run, переменные из .env)
	cd ledger && go run ./cmd/ledger

run-auth: ## Запустить Auth gRPC на хосте (go run, переменные из .env)
	cd auth && go run ./cmd/auth

run-gateway: ## Запустить Gateway на хосте (go run, переменные из .env)
	cd gateway && go run .
