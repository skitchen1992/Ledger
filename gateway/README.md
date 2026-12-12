# Gateway

HTTP API на порту 8080 и gRPC-клиент Ledger и Auth. Gateway не содержит бизнес-логики
и не подключается к PostgreSQL: каждый эндпоинт формирует gRPC-запрос из DTO,
вызывает `LedgerService` по адресу `LEDGER_ADDR` или `AuthService` по адресу
`AUTH_ADDR` и переводит ответ или код ошибки gRPC в HTTP-ответ. Прикладные
эндпоинты `/api/…` (кроме `/api/auth/…`) требуют JWT, который Gateway проверяет сам
секретом `JWT_SECRET`. Модуль не зависит от модулей Ledger и Auth; сгенерированный
код контрактов лежит в `ledger/v1/` (пакет `ledgerv1`) и `auth/v1/` (пакет `authv1`).

## Устройство

- `main.go` читает `REQUEST_TIMEOUT`, `SHUTDOWN_TIMEOUT`, `JWT_SECRET` (обязателен,
  не короче 32 байт), `LEDGER_ADDR` (по умолчанию `localhost:50051`), `AUTH_ADDR`
  (`localhost:50052`) и `GATEWAY_ADDR` (`:8080`), создаёт два `grpc.NewClient`
  без TLS, проверяет здоровье Ledger и Auth и пишет результат в лог, затем
  запускает HTTP-сервер. Соединения ленивые и восстанавливаются сами,
  поэтому Gateway стартует и при недоступных сервисах.
- `internal/api/api.go` — маршруты, вызовы `LedgerServiceClient`, `/ready`
  и маппинг кодов gRPC Ledger в HTTP (`ledgerErrorResponse`).
- `internal/api/auth.go` — проверка JWT (`authMiddleware`: только HS256,
  `iss=ledger-auth`, обязательные `exp` и `sub`), маршруты `/api/auth/register`
  и `/api/auth/login` и маппинг кодов gRPC Auth (`authErrorResponse`).
- `internal/api/dto.go` — JSON-DTO и их преобразование в protobuf.
- `internal/api/http.go`, `timeout.go` — разбор JSON, формат ошибок,
  логирование запросов и middleware таймаута.

`api.NewHandler(api.Config{Ledger, Auth, JWTSecret, RequestTimeout})` принимает
два `grpc.ClientConnInterface`: в работе — соединения с Ledger и Auth, в тестах —
с фейковыми серверами через `bufconn`. Порядок middleware: лог → таймаут →
проверка JWT → маршруты; контекст запроса с дедлайном передаётся в каждый gRPC-вызов.

| Маршрут | RPC | Успех |
| --- | --- | --- |
| `GET /ping` | — | `200 "pong"` |
| `GET /ready` | `grpc.health.v1.Health/Check` Ledger и Auth | `200 {"status":"ready"}`, иначе `503` |
| `POST /api/auth/register` | Auth `Register` | `201 {"id":…,"username":…}` |
| `POST /api/auth/login` | Auth `Login` | `200 {"access_token":…,"token_type":"Bearer","expires_in":…}` |
| `POST /api/transactions` | `AddTransaction` | `201` и сохранённая транзакция с `id` |
| `GET /api/transactions` | `ListTransactions` | `200`, массив в порядке добавления |
| `POST /api/budgets` | `SetBudget` | `201` и бюджет |
| `GET /api/budgets` | `ListBudgets` | `200`, массив по категории |
| `GET /api/reports/summary?from=&to=` | `GetReportSummary` | `200`, `{from, to, total, categories[{category, amount, limit?, budget_percent?}]}` |
| `GET /api/transactions/export.csv` | `ExportTransactionsCSV` | `200`, `text/csv` с `Content-Disposition: attachment` |
| `POST /api/transactions/bulk?workers=` | `ImportTransactions` | `200` и сводка |

Все маршруты после `/api/auth/…` в таблице требуют `Authorization: Bearer <token>`;
без него — `401 missing bearer token`, с неверным — `401 invalid token`,
с просроченным — `401 token expired` (заголовок `WWW-Authenticate: Bearer …`).
Коды gRPC Auth: `InvalidArgument` → `400`, `AlreadyExists` → `409 user already exists`,
`Unauthenticated` → `401 invalid username or password`.

Коды gRPC Ledger переводятся так: `InvalidArgument` → `400` с текстом ошибки,
`FailedPrecondition`/`Aborted` → `409 budget exceeded`, `DeadlineExceeded`/`Canceled`
→ `504 request timed out or canceled`, остальные (`Internal`, `Unavailable`, …) →
`500 internal server error` с причиной в логе. Ошибки JSON, неверные даты отчёта
и нечисловой `workers` дают `400` без вызова Ledger; неизвестные пути — `404`,
неподдерживаемые методы — `405` с заголовком `Allow`. Формат ошибок — `{"error":"…"}`.

## Запуск

В стенде Compose (из корня репозитория):

```sh
cp .env.example .env     # и задать JWT_SECRET: openssl rand -hex 32
make compose-up
curl -i http://localhost:8080/ready
```

На хосте, когда Ledger слушает `localhost:50051` (`make run-ledger`),
а Auth — `localhost:50052` (`make run-auth`):

```sh
make run-gateway
# или
cd gateway && JWT_SECRET=<тот же секрет, что у Auth> go run .
```

Образ: `docker build -t gateway ./gateway` — двухэтапный Dockerfile
(`golang:1.24-alpine` → `alpine:3.22`), соседний модуль для сборки не нужен.
В Compose контейнер получает `LEDGER_ADDR=ledger:${LEDGER_GRPC_PORT}`,
`AUTH_ADDR=auth:${AUTH_GRPC_PORT}` и `JWT_SECRET`, публикует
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

Тесты `internal/api` поднимают фейковые `LedgerService`, `AuthService` и health-сервисы
на `bufconn` и проверяют, какой gRPC-запрос сформирован, как ответ и коды
ошибок превращаются в HTTP, что дедлайн доходит до сервиса и что некорректный
JSON отклоняется без вызова. Тестовые токены подписываются в тестах независимо
от проверяющего кода: проверяются отсутствующий и испорченный токен, чужой секрет,
`alg=none`, HS512, истёкший `exp`, чужой `iss`, пустой `sub`. Бизнес-правила
проверяются в Ledger (`ledger/internal/grpcapi`) и Auth (`auth/internal/grpcapi`)
с настоящими сервисами.
