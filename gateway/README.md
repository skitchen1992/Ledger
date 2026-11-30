# Gateway

HTTP API на порту 8080 и gRPC-клиент Ledger. Gateway не содержит бизнес-логики
и не подключается к PostgreSQL: каждый эндпоинт формирует gRPC-запрос из DTO,
вызывает `LedgerService` по адресу `LEDGER_ADDR` и переводит ответ или код
ошибки gRPC в прежний HTTP-ответ. Модуль не зависит от модуля Ledger;
сгенерированный код контракта лежит в `ledger/v1/` (пакет `ledgerv1`).

## Устройство

- `main.go` читает `REQUEST_TIMEOUT`, `SHUTDOWN_TIMEOUT`, `LEDGER_ADDR`
  (по умолчанию `localhost:50051`) и `GATEWAY_ADDR` (`:8080`), создаёт
  `grpc.NewClient` без TLS, проверяет здоровье Ledger и пишет результат в лог,
  затем запускает HTTP-сервер. Соединение ленивое и восстанавливается само,
  поэтому Gateway стартует и при недоступном Ledger.
- `internal/api/api.go` — маршруты, вызовы `LedgerServiceClient`, `/ready`
  и маппинг кодов gRPC в HTTP (`ledgerErrorResponse`).
- `internal/api/dto.go` — прежние JSON-DTO и их преобразование в protobuf.
- `internal/api/http.go`, `timeout.go` — разбор JSON, формат ошибок,
  логирование запросов и middleware таймаута.

`api.NewHandlerWithTimeout(conn, timeout)` принимает `grpc.ClientConnInterface`:
в работе — соединение с Ledger, в тестах — соединение с фейковым сервером через
`bufconn`. Контекст запроса с дедлайном middleware передаётся в каждый gRPC-вызов.

| Маршрут | RPC Ledger | Успех |
| --- | --- | --- |
| `GET /ping` | — | `200 "pong"` |
| `GET /ready` | `grpc.health.v1.Health/Check` | `200 {"status":"ready"}`, иначе `503` |
| `POST /api/transactions` | `AddTransaction` | `201` и сохранённая транзакция с `id` |
| `GET /api/transactions` | `ListTransactions` | `200`, массив в порядке добавления |
| `POST /api/budgets` | `SetBudget` | `201` и бюджет |
| `GET /api/budgets` | `ListBudgets` | `200`, массив по категории |
| `GET /api/reports/summary?from=&to=` | `GetReportSummary` | `200`, объект «категория → сумма» |
| `POST /api/transactions/bulk?workers=` | `ImportTransactions` | `200` и сводка |

Коды gRPC переводятся так: `InvalidArgument` → `400` с текстом ошибки,
`FailedPrecondition`/`Aborted` → `409 budget exceeded`, `DeadlineExceeded`/`Canceled`
→ `504 request timed out or canceled`, остальные (`Internal`, `Unavailable`, …) →
`500 internal server error` с причиной в логе. Ошибки JSON, неверные даты отчёта
и нечисловой `workers` дают `400` без вызова Ledger; неизвестные пути — `404`,
неподдерживаемые методы — `405` с заголовком `Allow`. Формат ошибок — `{"error":"…"}`.

## Запуск

В стенде Compose (из корня репозитория):

```sh
cp .env.example .env
make compose-up
curl -i http://localhost:8080/ready
```

На хосте, когда Ledger слушает `localhost:50051` (`make run-ledger`):

```sh
make run-gateway
# или
cd gateway && LEDGER_ADDR=localhost:50051 REQUEST_TIMEOUT=2s go run .
```

Образ: `docker build -t gateway ./gateway` — двухэтапный Dockerfile
(`golang:1.24-alpine` → `alpine:3.22`), соседний модуль для сборки не нужен.
В Compose контейнер получает `LEDGER_ADDR=ledger:${LEDGER_GRPC_PORT}`, публикует
`${GATEWAY_PORT}:8080` и проверяется healthcheck-ом `wget -qO- http://localhost:8080/ready`.

Сценарии cURL, переменные окружения, таймауты, пакетный импорт и отчёт
описаны в [общем README](../README.md); развёртывание на виртуальной машине —
в [README_DEPLOY.md](README_DEPLOY.md).

## Проверки

Из каталога `gateway/`:

```sh
go test ./...
go vet ./...
go test -race ./...
```

Тесты `internal/api` поднимают фейковый `LedgerService` и health-сервис
на `bufconn` и проверяют, какой gRPC-запрос сформирован, как ответ и коды
ошибок превращаются в HTTP, что дедлайн доходит до Ledger и что некорректный
JSON отклоняется без вызова Ledger. Бизнес-правила проверяются в Ledger
(`ledger/internal/grpcapi`) с настоящим сервисом.
