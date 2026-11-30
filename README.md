# Gateway и Ledger

Учебный проект на Go. **Ledger** — отдельный процесс с gRPC-сервером (порт 50051):
бюджеты, расходы, проверка бюджета, конкурентный отчёт и пакетный импорт поверх
PostgreSQL. **Gateway** — HTTP API на порту 8080 и gRPC-клиент: каждый
HTTP-эндпоинт вызывает Ledger по gRPC, а прежние HTTP-контракты не меняются.
Вся конфигурация задаётся переменными окружения, управление — через `Makefile`,
стенд `db + migrate + ledger + gateway` поднимается одной командой в Docker Compose.

## Быстрый старт

Нужны Docker с Compose, Go и `make`. Из корня репозитория:

```sh
cp .env.example .env     # заполнить значения
make migrate-up          # применить миграции к локальной БД/compose
make compose-up          # поднять db + gateway + ledger
# проверки:
curl http://localhost:8080/ping
curl http://localhost:8080/api/transactions
```

`make migrate-up` поднимает контейнер `db`, ждёт его healthcheck и применяет
миграции Goose к `DATABASE_URL` из `.env` (база Compose через `localhost:5432`).
`make compose-up` собирает образы и ждёт, пока все сервисы станут `healthy`.
Перед стартом Ledger одноразовый сервис `migrate` ещё раз выполняет `goose up`
внутри сети Compose, поэтому на новой машине достаточно `make compose-up`.
Ожидаются `"pong"` и JSON-массив транзакций (`[]` для пустой базы).
Список целей — `make help`; остановка — `make compose-down`.
Пошаговый запуск на виртуальной машине: [gateway/README_DEPLOY.md](gateway/README_DEPLOY.md).

## Архитектура

```text
HTTP-клиент ──HTTP :8080──▶ Gateway ──gRPC :50051──▶ Ledger ──SQL──▶ PostgreSQL
                            (DTO, таймаут,            (валидация, бюджет,
                             коды gRPC → HTTP)         отчёт, импорт)
```

- `proto/ledger/v1/ledger.proto` — контракт `LedgerService` и сообщения.
- `ledger/` — модуль Ledger:
  - `domain/`, `service/`, `internal/repository/pg/` — сущности, бизнес-логика
    и SQL-репозитории (не менялись при переходе на gRPC);
  - `ledger/v1/` — сгенерированный код protobuf/gRPC;
  - `internal/grpcapi/` — реализация `LedgerServiceServer`: преобразование
    сообщений, вызов сервиса, перевод доменных ошибок в коды gRPC, лог вызовов;
  - `cmd/ledger/` — gRPC-сервер на `0.0.0.0:$LEDGER_GRPC_PORT` с health-сервисом
    и командой `ledger healthcheck`;
  - `app/` — фабрики сервиса и владение подключениями; `internal/db/` — пул PostgreSQL;
  - `cmd/ledger-http/`, `internal/httpapi/`, `internal/cache/` — необязательный
    прежний HTTP Ledger на 8081 со строгой валидацией и Redis-кэшем отчёта;
  - `migrations/` — SQL-миграции Goose;
  - `ledger.go` — прежнее хранилище в памяти с сохранённым API.
- `gateway/` — модуль Gateway: `main.go` (запуск, gRPC-клиент, корректное
  завершение), `internal/api/` (маршруты, DTO, middleware, маппинг ошибок),
  `ledger/v1/` — собственная копия сгенерированного кода.
- `docker-compose.yml`, `Makefile`, `.env.example` — стенд и управление.

Модули `gateway/` и `ledger/` имеют отдельные `go.mod`, корневого модуля нет.
Gateway больше не импортирует модуль Ledger: вход в бизнес-логику — только
gRPC-клиент. Каждый сервис импортирует свой локальный сгенерированный пакет
`ledgerv1`, поэтому общий модуль для кода protobuf не нужен.

Ledger обслуживает Gateway через `app.New(ctx)`: PostgreSQL без Redis
и прежняя совместимая валидация Gateway (необязательная и произвольная дата,
суммы без округления, порядок расходов `id ASC`). Подробности слоёв:
[ledger/README.md](ledger/README.md), [gateway/README.md](gateway/README.md).

## gRPC-контракт и генерация кода

`LedgerService` в `proto/ledger/v1/ledger.proto`:

| RPC | Запрос → ответ | HTTP-эндпоинт Gateway |
| --- | --- | --- |
| `AddTransaction` | `CreateTransactionRequest` → `Transaction` | `POST /api/transactions` |
| `ListTransactions` | `google.protobuf.Empty` → `ListTransactionsResponse` | `GET /api/transactions` |
| `SetBudget` | `CreateBudgetRequest` → `Budget` | `POST /api/budgets` |
| `ListBudgets` | `google.protobuf.Empty` → `ListBudgetsResponse` | `GET /api/budgets` |
| `GetReportSummary` | `ReportSummaryRequest{from, to}` → `ReportSummaryResponse{map<string,double> totals}` | `GET /api/reports/summary` |
| `ImportTransactions` | `ImportTransactionsRequest{transactions, optional workers}` → `ImportTransactionsResponse` | `POST /api/transactions/bulk` |

Поля сообщений повторяют доменные модели: `Transaction{id, amount, category,
description, date}`, `Budget{category, limit}`; суммы — `double`, дата — строка.
`ImportTransactions` добавлен к пяти обязательным методам, чтобы пакетный импорт
тоже шёл через gRPC: пул воркеров остаётся в Ledger. Отказ отдельного элемента
возвращается в ответе (`index`, `code`, `message`), а не ошибкой всего вызова.

Генерация требует `protoc` и плагинов Go:

```sh
brew install protobuf              # macOS; Ubuntu: sudo apt install -y protobuf-compiler
make proto-tools                   # go install protoc-gen-go v1.36.12 и protoc-gen-go-grpc v1.6.2
make proto                         # код в ledger/ledger/v1 и gateway/ledger/v1
```

`make proto-tools` закрепляет версии, которыми сгенерирован код в репозитории
(`go install …@latest` из задания ставит самые новые). Плагины ставятся
в `$(go env GOPATH)/bin`; `make proto` добавляет этот каталог в `PATH`.
Цель выполняет две команды `protoc`:

```sh
# генерация в пакет ledger
protoc -I ./proto \
  --go_out=./ledger --go_opt=paths=source_relative \
  --go-grpc_out=./ledger --go-grpc_opt=paths=source_relative \
  proto/ledger/v1/ledger.proto

# генерация в пакет gateway
protoc -I ./proto \
  --go_out=./gateway --go_opt=paths=source_relative \
  --go-grpc_out=./gateway --go-grpc_opt=paths=source_relative \
  proto/ledger/v1/ledger.proto
```

С `paths=source_relative` файл `ledger/v1/ledger.proto` превращается
в `<модуль>/ledger/v1/ledger.pb.go` и `ledger_grpc.pb.go` (пакет `ledgerv1`).
Сгенерированный код хранится в git; после изменения `.proto` выполните
`make proto` и закоммитьте обе копии.

### Ошибки: домен → gRPC → HTTP

| Ситуация в Ledger | Код gRPC | Ответ Gateway |
| --- | --- | --- |
| Невалидные данные (`ErrInvalidInput`, `Validate()`), неверный интервал отчёта или `workers` | `InvalidArgument`, текст ошибки | `400` с тем же текстом |
| Превышение бюджета (`ErrBudgetExceeded`) | `FailedPrecondition` | `409`, `budget exceeded` (так же для `Aborted`) |
| Истёк дедлайн или отменён вызов | `DeadlineExceeded` / `Canceled` | `504`, `request timed out or canceled` |
| Ошибка БД и прочие сбои | `Internal`, `internal server error` (причина — в логе Ledger) | `500`, `internal server error` |
| Ledger недоступен | `Unavailable` | `500`; `GET /ready` — `503` |

Ошибки JSON в теле запроса (`400 invalid JSON: …`), неверный формат дат отчёта
и нечисловой `workers` Gateway отклоняет сам, не вызывая Ledger. Формат ошибок
прежний: `{"error":"…"}`.

## Переменные окружения

`docker compose` подставляет их из shell или файла `.env`, `Makefile` читает
`.env` сам (значения из `.env` важнее переменных shell; разово —
`make migrate-up DATABASE_URL=…`). Шаблон с комментариями — [.env.example](.env.example).

| Переменная | По умолчанию | Кто читает | Назначение |
| --- | --- | --- | --- |
| `DB_USER`, `DB_PASS`, `DB_NAME` | `postgres`, `postgres`, `cashapp` | Compose | Пользователь, пароль и база PostgreSQL; из них Compose строит DSN контейнеров |
| `DB_PORT` | `5432` | Compose, Ledger | Порт PostgreSQL на `127.0.0.1` хоста; без `DATABASE_URL` — порт DSN Ledger |
| `DB_HOST` | `localhost` | Ledger | Хост PostgreSQL, если `DATABASE_URL` не задан |
| `DATABASE_URL` | не задан (в Makefile — `postgres://postgres:postgres@localhost:5432/cashapp?sslmode=disable`) | Ledger, Makefile | DSN; имеет приоритет над `DB_*`. В Compose: `postgres://…@db:5432/…` |
| `LEDGER_GRPC_PORT` | `50051` | Ledger, Compose | Порт gRPC-сервера, слушает `0.0.0.0` |
| `LEDGER_ADDR` | `localhost:50051` | Gateway | Адрес gRPC Ledger; в Compose `ledger:${LEDGER_GRPC_PORT}` |
| `GATEWAY_PORT` | `8080` | Compose | Порт Gateway на хосте (`${GATEWAY_PORT}:8080`) |
| `GATEWAY_ADDR` | `:8080` | Gateway | Адрес HTTP-сервера внутри процесса |
| `REQUEST_TIMEOUT` | `2s` | Gateway | Таймаут HTTP-запроса и дедлайн gRPC-вызова |
| `SHUTDOWN_TIMEOUT` | `5s` | Gateway, Ledger | Сколько ждать активные запросы при остановке |
| `REDIS_PORT` | `6379` | Compose | Порт Redis на `127.0.0.1` (профиль `cache`) |
| `REDIS_ADDR`, `REDIS_DB`, `REDIS_PASSWORD` | `localhost:6379`, `0`, пусто | HTTP Ledger | Подключение к Redis |
| `LEDGER_HTTP_ADDR` | `:8081` | HTTP Ledger | Адрес необязательного HTTP Ledger |

Длительности — положительные Go duration (`500ms`, `2s`); неверное значение
порта или длительности останавливает запуск с понятной ошибкой. `DB_USER`,
`DB_PASS`, `DB_NAME` инициализируют PostgreSQL только при создании пустого тома
и подставляются в URL без кодирования: не используйте в них `@ : / ? # % $`.
Пул PostgreSQL: 10 открытых, 5 простаивающих соединений, срок жизни 5 минут.

## Makefile

| Цель | Действие |
| --- | --- |
| `make build` | Собрать `bin/ledger`, `bin/ledger-http`, `bin/gateway` |
| `make test` | `go test ./...` в `ledger/` и `gateway/` |
| `make vet` | `gofmt -l` и `go vet ./...` в обоих модулях |
| `make proto-tools` | Установить `protoc-gen-go` и `protoc-gen-go-grpc` |
| `make proto` | Сгенерировать код из `proto/` в оба модуля |
| `make migrate-up` / `make migrate-down` | Поднять `db`, применить / откатить последнюю миграцию Goose для `DATABASE_URL`, показать статус |
| `make migrate-status` | Статус миграций |
| `make compose-up` / `make compose-down` | Собрать и поднять стенд с ожиданием healthcheck / остановить и удалить контейнеры (том сохраняется) |
| `make logs` | Поток логов `gateway`, `ledger`, `db` |
| `make ps` | Состояние контейнеров |
| `make run-ledger` / `make run-gateway` | Запустить сервис на хосте через `go run` с переменными из `.env` |

Goose v3.21.1 запускается через `go run` (только драйвер PostgreSQL), установка
не нужна; установленный бинарь подключается так: `make migrate-up GOOSE=goose`.

## Docker Compose

| Сервис | Образ | Порт на хосте | Назначение |
| --- | --- | --- | --- |
| `db` | `postgres:17-alpine` | `127.0.0.1:${DB_PORT}` | PostgreSQL, том `postgres_data`, healthcheck `pg_isready` |
| `migrate` | `./ledger`, этап `migrate` | — | `goose -dir /migrations postgres "$DATABASE_URL" up`, затем выход с кодом 0 |
| `ledger` | `./ledger` | — | gRPC :50051 только в сети Compose, healthcheck `./ledger healthcheck` |
| `gateway` | `./gateway` | `${GATEWAY_PORT}:8080` | HTTP API, `LEDGER_ADDR=ledger:50051`, healthcheck `wget -qO- http://localhost:8080/ready` |
| `redis` | `redis:7-alpine` | `127.0.0.1:${REDIS_PORT}` | Профиль `cache`: только для HTTP Ledger и интеграционных тестов |

Порядок старта задают `depends_on`: `migrate` ждёт `healthy` у `db`, `ledger` —
`db` и успешного завершения `migrate`, `gateway` — `db` и `healthy` у `ledger`.
Если миграция не применилась, Ledger не стартует. Приложения работают с
`restart: unless-stopped`. Dockerfile двухэтапные: `golang:1.24-alpine` собирает
статический бинарь (`CGO_ENABLED=0 -trimpath -ldflags="-s -w"`), `alpine:3.22`
запускает его от пользователя `app`. Gateway собирается из своего каталога
без соседнего модуля.

Пошаговый запуск с проверкой логов (те же шаги делает `make compose-up`):

```sh
docker compose up -d --wait db          # 1. PostgreSQL healthy
make migrate-up                          #    миграции Goose с хоста
docker compose up -d --build ledger      # 2. Ledger (сервис migrate выполнится перед ним)
docker compose logs ledger               #    Ledger gRPC server listening on 0.0.0.0:50051
docker compose up -d --build gateway     # 3. Gateway
docker compose logs gateway              #    Gateway connected to Ledger gRPC at LEDGER_ADDR=ledger:50051
docker compose ps                        #    db, ledger, gateway — (healthy); migrate — Exited (0)
```

Каждый gRPC-вызов виден в логе Ledger:
`grpc method=/ledger.v1.LedgerService/AddTransaction code=OK duration=…`;
каждый HTTP-запрос — в логе Gateway: `method=POST path=/api/transactions duration=…`.
Данные PostgreSQL переживают `make compose-down`; `docker compose down -v` удаляет
и том — после этого `make compose-up` создаст пустую базу и применит миграции.

## Проверка эндпоинтов

Категория должна быть новой: данные сохраняются между запусками.

```sh
curl -i http://localhost:8080/ping
curl -i http://localhost:8080/ready
curl -i -X POST http://localhost:8080/api/budgets \
  -H 'Content-Type: application/json' -d '{"category":"grpc-еда","limit":500}'
curl -i http://localhost:8080/api/budgets
curl -i -X POST http://localhost:8080/api/transactions \
  -H 'Content-Type: application/json' \
  -d '{"amount":450,"category":"grpc-еда","description":"ланч","date":"2026-11-06"}'
curl -i http://localhost:8080/api/transactions
curl -i 'http://localhost:8080/api/reports/summary?from=2026-11-01&to=2026-11-30'
curl -i -X POST 'http://localhost:8080/api/transactions/bulk?workers=2' \
  -H 'Content-Type: application/json' \
  -d '[{"amount":30,"category":"grpc-еда","date":"2026-11-07"},{"amount":0,"category":"grpc-еда"},{"amount":100,"category":"grpc-еда"}]'
docker compose exec db psql -U postgres -d cashapp -c 'TABLE budgets; TABLE expenses;'
```

Ожидаются: `200` `"pong"`; `200` `{"status":"ready"}`; `201`; `200` со списком
бюджетов; `201` с назначенным `id`; `200` со списком транзакций; `200` с
`"grpc-еда":450`; `200` и
`{"accepted":1,"rejected":2,"errors":[{"index":1,"error":"transaction amount must be a positive finite number"},{"index":2,"error":"budget exceeded"}]}`.
Строки видны в таблицах `budgets` и `expenses`.

Коды ошибок:

```sh
# 409 — превышение бюджета
curl -i -X POST http://localhost:8080/api/transactions \
  -H 'Content-Type: application/json' -d '{"amount":100,"category":"grpc-еда"}'
# 400 — валидация в Ledger (InvalidArgument) и ошибка JSON в Gateway
curl -i -X POST http://localhost:8080/api/transactions \
  -H 'Content-Type: application/json' -d '{"amount":0,"category":"grpc-еда"}'
curl -i -X POST http://localhost:8080/api/transactions \
  -H 'Content-Type: application/json' -d '{"amount":"x"}'
curl -i 'http://localhost:8080/api/reports/summary?from=2026-11-30&to=2026-11-01'
# 504 — запрос дольше REQUEST_TIMEOUT: таблица заблокирована на 4 секунды
docker compose exec -T db psql -U postgres -d cashapp \
  -c 'BEGIN; LOCK TABLE expenses IN ACCESS EXCLUSIVE MODE; SELECT pg_sleep(4); ROLLBACK;' &
sleep 1; curl -i http://localhost:8080/api/transactions; wait
# 500 и 503 — Ledger остановлен
docker compose stop ledger
sleep 25; curl -i http://localhost:8080/api/budgets; curl -i http://localhost:8080/ready
docker compose start ledger
```

При блокировке Gateway отвечает `504` через 2 секунды, а в логе Ledger видна
отмена: `ListTransactions code=Canceled`. Сразу после остановки Ledger клиент
gRPC ещё пытается соединиться по прежнему адресу, и запрос ждёт до
`REQUEST_TIMEOUT` (`504`), а `/ready` по своему таймауту отвечает `503`.
Когда попытка соединения завершается ошибкой (до 20 секунд — минимальный
таймаут соединения gRPC), вызовы сразу получают `Unavailable`: API отвечает
`500`, `/ready` — `503`, `/ping` — `200`.
Gateway не перезапускается: после `docker compose start ledger` соединение
восстанавливается само, и `/ready` снова возвращает `200`.

## Готовность и корректное завершение

- `GET /ping` — liveness: `200` и `"pong"`, Ledger не вызывается.
- `GET /ready` — readiness: Gateway вызывает стандартный gRPC health-сервис Ledger
  (`grpc.health.v1.Health/Check` для `ledger.v1.LedgerService`) с отдельным
  таймаутом 1 секунда. `SERVING` → `200 {"status":"ready"}`, иначе
  `503 {"error":"ledger is not ready"}` с причиной в логе. Healthcheck Compose
  у `gateway` проверяет именно `/ready`.
- Ledger сообщает `SERVING` после подключения к PostgreSQL и проверки схемы.
  `ledger healthcheck` (healthcheck контейнера) запрашивает тот же статус по
  `127.0.0.1:$LEDGER_GRPC_PORT`.
- При старте Gateway проверяет здоровье Ledger и пишет в лог результат.
  Недоступный Ledger не мешает запуску: соединение устанавливается лениво
  и восстанавливается автоматически, `/ready` отвечает `503`, пока Ledger не готов.
- По `SIGTERM`/`SIGINT` (`docker compose stop`, `Ctrl+C`) Ledger переводит
  health в `NOT_SERVING`, перестаёт принимать вызовы и ждёт активные
  (`GracefulStop`) не дольше `SHUTDOWN_TIMEOUT`, затем прерывает оставшиеся
  и закрывает пул PostgreSQL. Gateway закрывает слушатель, дожидается активных
  HTTP-запросов (`http.Server.Shutdown`) с тем же лимитом и закрывает
  gRPC-соединение. Оба процесса пишут в лог начало и конец остановки.

## PostgreSQL и миграции

Миграции Goose v3.21.1 лежат в `ledger/migrations/`; каждый файл содержит
секции `-- +goose Up` и `-- +goose Down`. Приложения миграции не запускают:
фабрика Ledger проверяет схему и при её отсутствии завершает запуск с подсказкой
применить миграции. Применение — `make migrate-up` с хоста или сервис `migrate`
в Compose; вручную из корня репозитория:

```sh
goose -dir ./ledger/migrations postgres "$DATABASE_URL" up
goose -dir ./ledger/migrations postgres "$DATABASE_URL" status
```

`00001_budgets.sql` и `00002_expenses.sql` создают таблицы и индекс
`(category, date)`. `00003_gateway_compatibility.sql` расширяет денежные поля
до `NUMERIC` без заданных точности и масштаба и меняет дату на `TEXT`: Gateway
сохраняет положительные конечные `float64` без округления до копеек и
необязательные/произвольные строковые даты; существующие даты остаются
в формате `YYYY-MM-DD`. Для строк с NUL (`\u0000`) репозиторий обратимо
экранирует NUL и обратные слеши.

Откат последней миграции — `make migrate-down`, всех миграций —
`goose -dir ./ledger/migrations postgres "$DATABASE_URL" down-to 0`.
Откат миграции 3 сначала проверяет все значения и отказывается от преобразования,
если дата или сумма не представимы в прежних `DATE` и `NUMERIC(14,2)` без потери
или строка содержит NUL. Откат миграций 1–2 удаляет таблицы вместе с данными.
После отката выполните `make migrate-up`: Ledger требует схему миграции 3.

## Запуск на хосте без контейнеров приложений

```sh
cp .env.example .env
make migrate-up      # PostgreSQL в Compose + миграции
make run-ledger      # терминал 1: gRPC на 0.0.0.0:50051
make run-gateway     # терминал 2: HTTP на :8080, LEDGER_ADDR=localhost:50051
```

Контейнер `gateway` тоже занимает порт 8080: перед `make run-gateway` выполните
`docker compose stop gateway` или задайте другой `GATEWAY_ADDR`. Оба процесса
работают до `Ctrl+C` и завершаются так же корректно, как в контейнерах.

## Таймауты запросов

Middleware Gateway оборачивает все маршруты, создаёт `context.WithTimeout`
(`REQUEST_TIMEOUT`, по умолчанию **2 секунды**) и передаёт контекст в обработчик.
Обработчики передают его в gRPC-вызов, поэтому дедлайн уходит в Ledger
(заголовок `grpc-timeout`) и отменяет SQL-запросы, работников отчёта и импорта.
Внутренний лимит операций Ledger — 5 секунд; он не продлевает таймаут Gateway.
Более ранний дедлайн родительского контекста сохраняется.

При дедлайне или отмене контекста API возвращает **504 Gateway Timeout** и
`{"error":"request timed out or canceled"}` с `Content-Type: application/json; charset=utf-8`.
Middleware буферизует ответ до завершения обработчика, поэтому при отмене не
смешиваются успешный JSON и ошибка. Медленное чтение HTTP-тела ограничивается
тем же дедлайном; такой запрос не доходит до Ledger.

## Сводка расходов

`GET /api/reports/summary?from=YYYY-MM-DD&to=YYYY-MM-DD` возвращает суммы
расходов по категориям, обе границы включаются: `{"еда":1234.56,"транспорт":789}`,
без расходов — `{}`. Некорректная или отсутствующая дата — `400` от Gateway,
`from > to` — `400` от Ledger (`InvalidArgument`). Учитываются только расходы
с корректной датой `YYYY-MM-DD`; произвольные и пустые даты остаются в истории
и бюджете.

Ledger (`GetReportSummary`) получает категории за период и запускает отдельную
горутину с `QueryRowContext` для суммы каждой категории; `sync.WaitGroup` ждёт всех,
результаты пишутся в отдельные элементы среза и складываются как точные десятичные
значения после `Wait()`. Ошибка отменяет остальных работников. Heartbeat с
`time.Ticker` пишет лог каждые 400 мс и останавливается до возврата. Отчёт для
Gateway считается без Redis.

## Пакетный импорт транзакций

`POST /api/transactions/bulk` принимает JSON-массив транзакций в формате
одиночного POST (`description` и `date` необязательны, `id` игнорируется).
Gateway разбирает весь массив, проверяет, что `workers` — целое число,
и вызывает `ImportTransactions`; диапазон 1–32 и значение по умолчанию 4
проверяет Ledger. Ответ `200` возвращается, даже если часть элементов отклонена:

```json
{"accepted":2,"rejected":1,"errors":[{"index":1,"error":"transaction amount must be a positive finite number"}]}
```

`errors` упорядочены по `index` (позиция в массиве с нуля); тексты совпадают
с одиночным POST: описание ошибки валидации, `budget exceeded` или
`internal server error` (причина — в логе Ledger).

| Ситуация | Статус | Тело |
| --- | --- | --- |
| Импорт завершён, включая частичные отказы | `200` | сводка |
| Не JSON-массив, ошибка JSON или типа поля в любом элементе, `null` | `400` | `{"error":"invalid JSON: …"}`, Ledger не вызывается |
| `workers` не число | `400` | `{"error":"workers must be an integer between 1 and 32"}` |
| `workers` вне 1–32 | `400` | `{"error":"invalid input: workers must be between 1 and 32"}` |
| Таймаут `REQUEST_TIMEOUT` или отмена | `504` | `{"error":"request timed out or canceled"}` |
| Метод, отличный от POST | `405` | `{"error":"method not allowed"}`, `Allow: POST` |

Конвейер в `ledger/service/import.go`: канал `jobs` с элементами и индексами,
N воркеров вызывают `CreateTransaction` (валидация, проверка бюджета и вставка
в одной `UnitOfWork` под блокировкой категории), результаты идут в `results`,
`sync.WaitGroup` закрывает его после воркеров, единственный коллектор считает
`accepted`/`rejected` через `atomic` и сортирует ошибки. Порядок обработки между
воркерами не определён; с `workers=1` элементы идут строго по порядку.

При дедлайне воркеры прекращают брать задания, Ledger дожидается их, пишет
в лог частичную сводку (`bulk import interrupted: accepted=… rejected=… unprocessed=…`)
и завершает вызов `DeadlineExceeded`; Gateway отвечает `504`. Элементы,
сохранённые до отмены, остаются в БД — перед повтором проверьте `GET /api/transactions`.

## Необязательный HTTP Ledger и Redis

Прежний HTTP API Ledger сохранён как отдельная команда `ledger/cmd/ledger-http`
(порт `8081`, `LEDGER_HTTP_ADDR`). Он использует фабрику `app.NewReporting`:
строгую валидацию (обязательная дата `YYYY-MM-DD`, суммы до двух знаков и не более
`999999999999.99`), порядок расходов `date DESC, id DESC` и кэш отчёта в Redis
на 30 секунд. В стенд Compose он не входит; при одинаковом DSN данные общие с Gateway.

```sh
docker compose up -d --wait db redis
export REDIS_ADDR='localhost:6379'
(cd ledger && go run ./cmd/ledger-http)
curl -i 'http://localhost:8081/api/reports/summary?from=2026-11-01&to=2026-11-30'
curl -i 'http://localhost:8081/api/reports/summary?from=2026-11-01&to=2026-11-30'
```

Первый запрос пишет `cache miss` и сохраняет JSON по ключу
`report:summary:2026-11-01:2026-11-30` с TTL 30 секунд, второй — `cache hit`.
Формат ответа: `{"from":…,"to":…,"total":…,"categories":[{"category":…,"amount":…}]}`.
Ошибка Redis во время работы логируется, отчёт считается по PostgreSQL.
Остальные маршруты и примеры — в [ledger/README.md](ledger/README.md).

## Проверки разработки

```sh
make vet                                  # gofmt -l . и go vet
make test                                 # go test ./... в обоих модулях
(cd ledger && go test -race ./...)
(cd gateway && go test -race ./...)
```

- `ledger/internal/grpcapi/` проверяет gRPC-сервер через `bufconn` с настоящим
  `service.New` и репозиториями в памяти: бизнес-правила, коды и тексты ошибок,
  сохранность данных при отказах, распространение дедлайна, импорт, логи.
- `ledger/cmd/ledger/` проверяет конфигурацию, health и корректное завершение
  gRPC-сервера, `ledger healthcheck`.
- `gateway/internal/api/` проверяет трансляцию HTTP ↔ gRPC на управляемом
  фейковом gRPC-сервере: DTO, маппинг кодов в HTTP, отклонение JSON до вызова
  Ledger, передачу дедлайна, `/ready`. Бизнес-логику Gateway больше не содержит.

Интеграционные тесты требуют отдельной доступной PostgreSQL и Redis; без
переменных ниже они пропускаются. SQL-тесты изолируют данные отдельной схемой,
Redis-тесты используют собственные ключи в БД 0:

```sh
docker compose up -d --wait db redis
export LEDGER_TEST_DATABASE_URL='postgres://postgres:postgres@localhost:5432/cashapp?sslmode=disable'
export LEDGER_TEST_REDIS_ADDR='localhost:6379'
(cd ledger && go test ./... -count=1)
```

Правила разработки — [AGENTS.md](AGENTS.md) и каталог [rules](rules/).
