# Gateway, Ledger и Auth

Учебный проект на Go. **Ledger** — отдельный процесс с gRPC-сервером (порт 50051):
бюджеты, расходы, проверка бюджета, конкурентный отчёт и пакетный импорт поверх
PostgreSQL. **Auth** — gRPC-сервер (порт 50052): регистрация и логин пользователей,
выдача JWT. **Gateway** — HTTP API на порту 8080 и gRPC-клиент обоих сервисов:
проверяет JWT на прикладных эндпоинтах и вызывает Ledger по gRPC, а прежние
HTTP-контракты не меняются. Вся конфигурация задаётся переменными окружения,
управление — через `Makefile`, стенд `db + migrate + auth-migrate + ledger + auth + gateway`
поднимается одной командой в Docker Compose. Интерфейс пользователя — Google Таблица
со скриптом Apps Script из `sheets/`: траты и бюджеты вносятся в листы, отчёт
и выгрузка возвращаются в них (раздел «Google Таблицы»).

## Быстрый старт

Нужны Docker с Compose, Go и `make`. Из корня репозитория:

```sh
cp .env.example .env     # заполнить значения
openssl rand -hex 32     # вставить результат в строку JWT_SECRET= файла .env
make migrate-up          # применить миграции Ledger и Auth к локальной БД/compose
make compose-up          # поднять db + ledger + auth + gateway
# проверки:
curl http://localhost:8080/ping
curl -X POST http://localhost:8080/api/auth/register \
  -H 'Content-Type: application/json' -d '{"username":"alice","password":"correct horse"}'
TOKEN=$(curl -s -X POST http://localhost:8080/api/auth/login \
  -H 'Content-Type: application/json' -d '{"username":"alice","password":"correct horse"}' \
  | sed -E 's/.*"access_token":"([^"]+)".*/\1/')
curl -H "Authorization: Bearer $TOKEN" http://localhost:8080/api/transactions
```

`JWT_SECRET` обязателен: без него `docker compose` (а значит, и цели `make`,
которые его вызывают) останавливается с подсказкой. `make migrate-up` поднимает
контейнер `db`, ждёт его healthcheck и применяет миграции Goose Ledger и Auth
к `DATABASE_URL` из `.env` (база Compose через `localhost:5432`).
`make compose-up` собирает образы и ждёт, пока все сервисы станут `healthy`.
Перед стартом Ledger и Auth одноразовые сервисы `migrate` и `auth-migrate` ещё раз
выполняют `goose up` внутри сети Compose, поэтому на новой машине достаточно
`make compose-up`. Ожидаются `"pong"`, `201` с `{"id":…,"username":"alice"}`
и JSON-массив транзакций (`[]` для пустой базы). Без заголовка `Authorization`
прикладные эндпоинты отвечают `401` — см. [Аутентификация](#аутентификация-auth-и-jwt).
Список целей — `make help`; остановка — `make compose-down`.
Пошаговый запуск на виртуальной машине: [gateway/README_DEPLOY.md](gateway/README_DEPLOY.md).

## Архитектура

```text
HTTP-клиент ──HTTP :8080──▶ Gateway ──gRPC :50051──▶ Ledger ──SQL──▶ PostgreSQL
(Bearer JWT)                (JWT, DTO,                (валидация, бюджет,     ▲
                             таймаут,                  отчёт, импорт)         │
                             коды gRPC → HTTP)                                │
                               └─────gRPC :50052──▶ Auth ──SQL (users)───────┘
                                                    (bcrypt, выдача JWT)
```

- `proto/ledger/v1/ledger.proto` — контракт `LedgerService` и сообщения;
  `proto/auth/v1/auth.proto` — контракт `AuthService` (регистрация и логин).
- `ledger/` — модуль Ledger:
  - `domain/`, `service/`, `internal/repository/pg/` — сущности, бизнес-логика
    и SQL-репозитории (не менялись при переходе на gRPC);
  - `ledger/v1/` — сгенерированный код protobuf/gRPC;
  - `internal/grpcapi/` — реализация `LedgerServiceServer`: преобразование
    сообщений, вызов сервиса, перевод доменных ошибок в коды gRPC, лог вызовов;
  - `cmd/ledger/` — gRPC-сервер на `0.0.0.0:$LEDGER_GRPC_PORT` с health-сервисом
    и командой `ledger healthcheck`;
  - `app/` — фабрики сервиса и владение подключениями; `internal/db/` — пул PostgreSQL,
    `internal/cache/` — Redis-кеш сумм отчёта;
  - `cmd/ledger-http/`, `internal/httpapi/` — необязательный прежний HTTP Ledger
    на 8081 со строгой валидацией;
  - `migrations/` — SQL-миграции Goose;
  - `ledger.go` — прежнее хранилище в памяти с сохранённым API.
- `auth/` — модуль Auth (подробнее — [auth/README.md](auth/README.md)):
  - `domain/` — пользователь, правила логина и пароля, контракт репозитория;
  - `service/` — регистрация и логин: нормализация логина, хеш bcrypt, выдача токена;
  - `internal/token/` — подпись JWT (HS256); `internal/repository/pg/` — таблица `users`;
  - `internal/grpcapi/` — `AuthServiceServer` и перевод ошибок в коды gRPC;
  - `cmd/auth/` — gRPC-сервер на `0.0.0.0:$AUTH_GRPC_PORT` с health-сервисом
    и командой `auth healthcheck`; `migrations/` — SQL-миграции Goose;
  - `auth/v1/` — сгенерированный код protobuf/gRPC.
- `gateway/` — модуль Gateway: `main.go` (запуск, gRPC-клиенты Ledger и Auth,
  корректное завершение), `internal/api/` (маршруты, DTO, проверка JWT, middleware,
  маппинг ошибок), `ledger/v1/` и `auth/v1/` — собственные копии сгенерированного кода.
- `docker-compose.yml`, `Makefile`, `.env.example` — стенд и управление.
- `sheets/` — Google Apps Script для таблицы: `Code.gs`, манифест `appsscript.json`
  и тесты в Node.js (`test/`).

Модули `gateway/`, `ledger/` и `auth/` имеют отдельные `go.mod`, корневого модуля нет.
Gateway не импортирует модули Ledger и Auth: вход в них — только gRPC-клиенты.
Каждый сервис импортирует свои локальные сгенерированные пакеты `ledgerv1`
и `authv1`, поэтому общий модуль для кода protobuf не нужен.

Ledger обслуживает Gateway через `app.New(ctx)`: PostgreSQL, Redis-кеш отчёта
(если задан `REDIS_ADDR`, в Compose — всегда) и валидация Gateway: обязательная
дата `YYYY-MM-DD`, положительные суммы без округления, порядок расходов `id ASC`.
Подробности слоёв:
[ledger/README.md](ledger/README.md), [gateway/README.md](gateway/README.md).

## gRPC-контракт и генерация кода

`LedgerService` в `proto/ledger/v1/ledger.proto`:

| RPC | Запрос → ответ | HTTP-эндпоинт Gateway |
| --- | --- | --- |
| `AddTransaction` | `CreateTransactionRequest` → `Transaction` | `POST /api/transactions` |
| `ListTransactions` | `google.protobuf.Empty` → `ListTransactionsResponse` | `GET /api/transactions` |
| `SetBudget` | `CreateBudgetRequest` → `Budget` | `POST /api/budgets` |
| `ListBudgets` | `google.protobuf.Empty` → `ListBudgetsResponse` | `GET /api/budgets` |
| `GetReportSummary` | `ReportSummaryRequest{from, to}` → `ReportSummaryResponse{from, to, total, categories[{category, amount, optional limit, optional budget_percent}]}` | `GET /api/reports/summary` |
| `ImportTransactions` | `ImportTransactionsRequest{transactions, optional workers}` → `ImportTransactionsResponse` | `POST /api/transactions/bulk` |
| `ExportTransactionsCSV` | `google.protobuf.Empty` → `CSVFile{bytes content}` | `GET /api/transactions/export.csv` |

Поля сообщений повторяют доменные модели: `Transaction{id, amount, category,
description, date}`, `Budget{category, limit}`; суммы — `double`, дата — строка.
`ImportTransactions` и `ExportTransactionsCSV` добавлены к пяти обязательным методам,
чтобы пакетный импорт и экспорт тоже шли через gRPC: пул воркеров и формирование
CSV остаются в Ledger. Отказ отдельного элемента
возвращается в ответе (`index`, `code`, `message`), а не ошибкой всего вызова.

`AuthService` в `proto/auth/v1/auth.proto`:

| RPC | Запрос → ответ | HTTP-эндпоинт Gateway |
| --- | --- | --- |
| `Register` | `RegisterRequest{username, password}` → `RegisterResponse{user_id, username}` | `POST /api/auth/register` |
| `Login` | `LoginRequest{username, password}` → `LoginResponse{access_token, token_type, expires_in}` | `POST /api/auth/login` |

Генерация требует `protoc` и плагинов Go:

```sh
brew install protobuf              # macOS; Ubuntu: sudo apt install -y protobuf-compiler
make proto-tools                   # go install protoc-gen-go v1.36.12 и protoc-gen-go-grpc v1.6.2
make proto                         # код в ledger/ledger/v1, auth/auth/v1, gateway/{ledger,auth}/v1
```

`make proto-tools` закрепляет версии, которыми сгенерирован код в репозитории
(`go install …@latest` из задания ставит самые новые). Плагины ставятся
в `$(go env GOPATH)/bin`; `make proto` добавляет этот каталог в `PATH`.
Цель выполняет три команды `protoc`:

```sh
# генерация в пакет ledger
protoc -I ./proto \
  --go_out=./ledger --go_opt=paths=source_relative \
  --go-grpc_out=./ledger --go-grpc_opt=paths=source_relative \
  proto/ledger/v1/ledger.proto

# генерация в пакет auth
protoc -I ./proto \
  --go_out=./auth --go_opt=paths=source_relative \
  --go-grpc_out=./auth --go-grpc_opt=paths=source_relative \
  proto/auth/v1/auth.proto

# генерация обоих контрактов в пакет gateway
protoc -I ./proto \
  --go_out=./gateway --go_opt=paths=source_relative \
  --go-grpc_out=./gateway --go-grpc_opt=paths=source_relative \
  proto/ledger/v1/ledger.proto proto/auth/v1/auth.proto
```

С `paths=source_relative` файл `ledger/v1/ledger.proto` превращается
в `<модуль>/ledger/v1/ledger.pb.go` и `ledger_grpc.pb.go` (пакет `ledgerv1`),
`auth/v1/auth.proto` — в `<модуль>/auth/v1/auth.pb.go` и `auth_grpc.pb.go` (пакет `authv1`).
Сгенерированный код хранится в git; после изменения `.proto` выполните
`make proto` и закоммитьте все копии.

### Ошибки: домен → gRPC → HTTP

| Ситуация в Ledger | Код gRPC | Ответ Gateway |
| --- | --- | --- |
| Невалидные данные (`ErrInvalidInput`, `Validate()`), неверный интервал отчёта или `workers` | `InvalidArgument`, текст ошибки | `400` с тем же текстом |
| Превышение бюджета (`ErrBudgetExceeded`) | `FailedPrecondition` | `409`, `budget exceeded` (так же для `Aborted`) |
| Истёк дедлайн или отменён вызов | `DeadlineExceeded` / `Canceled` | `504`, `request timed out or canceled` |
| Ошибка БД и прочие сбои | `Internal`, `internal server error` (причина — в логе Ledger) | `500`, `internal server error` |
| Ledger недоступен | `Unavailable` | `500`; `GET /ready` — `503` |

Ошибки Auth переводятся так же: `InvalidArgument` (невалидный логин или пароль) — `400`
с текстом ошибки, `AlreadyExists` — `409 user already exists`, `Unauthenticated` —
`401 invalid username or password`, `DeadlineExceeded`/`Canceled` — `504`,
остальные (включая недоступный Auth) — `500`. Запрос к прикладному эндпоинту без
действительного токена Gateway отклоняет сам с `401` (см. ниже), не вызывая Ledger.

Ошибки JSON в теле запроса (`400 invalid JSON: …`), неверный формат дат отчёта
и нечисловой `workers` Gateway отклоняет сам, не вызывая Ledger или Auth. Формат ошибок
прежний: `{"error":"…"}`.

## Аутентификация (Auth и JWT)

Публичны только `GET /ping`, `GET /ready`, `POST /api/auth/register`
и `POST /api/auth/login`. Все остальные эндпоинты `/api/…` требуют заголовок
`Authorization: Bearer <access_token>`.

1. `POST /api/auth/register` с `{"username":"…","password":"…"}` создаёт пользователя:
   `201 {"id":1,"username":"alice"}`. Логин — 3–64 символа (буквы, цифры, `. _ - @ +`,
   подходит e-mail), хранится в нижнем регистре без пробелов по краям: `Alice`
   и `alice` — один пользователь. Пароль — 8–72 байта (предел bcrypt). Ошибки:
   `400` с причиной, `409 user already exists`.
2. `POST /api/auth/login` с теми же полями возвращает
   `200 {"access_token":"<JWT>","token_type":"Bearer","expires_in":86400}`;
   неверный логин или пароль — одинаковый `401 invalid username or password`.
3. Токен передаётся в каждом запросе к прикладным эндпоинтам.

```sh
# регистрация и получение токена
curl -i -X POST http://localhost:8080/api/auth/register \
  -H 'Content-Type: application/json' -d '{"username":"alice","password":"correct horse"}'
TOKEN=$(curl -s -X POST http://localhost:8080/api/auth/login \
  -H 'Content-Type: application/json' -d '{"username":"alice","password":"correct horse"}' \
  | sed -E 's/.*"access_token":"([^"]+)".*/\1/')

# вызов защищённого API
curl -i http://localhost:8080/api/budgets -H "Authorization: Bearer $TOKEN"

# без токена и с испорченным токеном — 401
curl -i http://localhost:8080/api/budgets
curl -i http://localhost:8080/api/budgets -H "Authorization: Bearer ${TOKEN}x"
```

Auth хранит пользователей в таблице `users` той же базы PostgreSQL (только хеш
bcrypt с cost 10, пароль не хранится) и подписывает токен алгоритмом HS256 секретом
`JWT_SECRET`. Claims: `iss=ledger-auth`, `sub` — ID пользователя, `username`, `iat`, `exp`
(через `JWT_TTL`, по умолчанию 24 часа). Gateway проверяет токен сам, тем же
`JWT_SECRET`, без вызова Auth: принимается только HS256 (`alg=none` и другие
алгоритмы отклоняются), обязательны `iss=ledger-auth`, непустой `sub` и непросроченный `exp`.
Поэтому уже выданные токены работают и при остановленном Auth, а смена `JWT_SECRET`
сразу делает их недействительными. Токен нельзя отозвать до истечения `exp`.

| Ситуация | Ответ Gateway |
| --- | --- |
| Нет заголовка `Authorization`, схема не `Bearer` или пустой токен | `401 {"error":"missing bearer token"}`, `WWW-Authenticate: Bearer realm="ledger"` |
| Подпись, алгоритм, `iss`, `sub` или формат неверны, нет `exp` | `401 {"error":"invalid token"}`, `WWW-Authenticate: …, error="invalid_token"` |
| Истёк `exp` | `401 {"error":"token expired"}` |

Причина отказа пишется в лог Gateway (`reject token for GET /api/budgets: token is expired`),
сам токен и пароли не логируются. Вход с неизвестным логином занимает столько же
времени, сколько с неверным паролем: Auth сравнивает пароль с заранее созданным
хешем, чтобы по времени ответа нельзя было перебирать логины.

## Переменные окружения

`docker compose` подставляет их из shell или файла `.env`, `Makefile` читает
`.env` сам (значения из `.env` важнее переменных shell; разово —
`make migrate-up DATABASE_URL=…`). Шаблон с комментариями — [.env.example](.env.example).

| Переменная | По умолчанию | Кто читает | Назначение |
| --- | --- | --- | --- |
| `DB_USER`, `DB_PASS`, `DB_NAME` | `postgres`, `postgres`, `cashapp` | Compose | Пользователь, пароль и база PostgreSQL; из них Compose строит DSN контейнеров |
| `DB_PORT` | `5432` | Compose, Ledger | Порт PostgreSQL на `127.0.0.1` хоста; без `DATABASE_URL` — порт DSN Ledger |
| `DB_HOST` | `localhost` | Ledger | Хост PostgreSQL, если `DATABASE_URL` не задан |
| `DATABASE_URL` | не задан (в Makefile — `postgres://postgres:postgres@localhost:5432/cashapp?sslmode=disable`) | Ledger, Auth, Makefile | DSN; у Ledger имеет приоритет над `DB_*`, Auth без него не стартует. В Compose: `postgres://…@db:5432/…` |
| `LEDGER_GRPC_PORT` | `50051` | Ledger, Compose | Порт gRPC-сервера, слушает `0.0.0.0` |
| `LEDGER_ADDR` | `localhost:50051` | Gateway | Адрес gRPC Ledger; в Compose `ledger:${LEDGER_GRPC_PORT}` |
| `AUTH_GRPC_PORT` | `50052` | Auth, Compose | Порт gRPC-сервера Auth, слушает `0.0.0.0` |
| `AUTH_ADDR` | `localhost:50052` | Gateway | Адрес gRPC Auth; в Compose `auth:${AUTH_GRPC_PORT}` |
| `JWT_SECRET` | **нет, обязателен** | Auth, Gateway, Compose | Общий секрет HS256 не короче 32 байт: `openssl rand -hex 32`. Без него Auth и Gateway не стартуют, а Compose не запускает стенд |
| `JWT_TTL` | `24h` | Auth | Срок действия токена (`expires_in` в ответе логина) |
| `GATEWAY_PORT` | `8080` | Compose | Порт Gateway на хосте (`${GATEWAY_PORT}:8080`) |
| `GATEWAY_ADDR` | `:8080` | Gateway | Адрес HTTP-сервера внутри процесса |
| `REQUEST_TIMEOUT` | `2s` | Gateway | Таймаут HTTP-запроса и дедлайн gRPC-вызова |
| `SHUTDOWN_TIMEOUT` | `5s` | Gateway, Ledger, Auth | Сколько ждать активные запросы при остановке |
| `REDIS_PORT` | `6379` | Compose | Порт Redis на `127.0.0.1` |
| `REDIS_ADDR` | не задан (в `.env.example` — `localhost:6379`) | Ledger, HTTP Ledger | Адрес Redis. gRPC Ledger без него работает без кеша отчёта, HTTP Ledger берёт `localhost:6379`. В Compose: `redis:6379` |
| `REDIS_DB`, `REDIS_PASSWORD` | `0`, пусто | Ledger, HTTP Ledger | Номер базы и пароль Redis |
| `LEDGER_HTTP_ADDR` | `:8081` | HTTP Ledger | Адрес необязательного HTTP Ledger |

Длительности — положительные Go duration (`500ms`, `2s`); неверное значение
порта, длительности или короткий `JWT_SECRET` останавливает запуск с понятной ошибкой.
`JWT_SECRET` — секрет: храните его только в `.env` (файл не в git) и не публикуйте. `DB_USER`,
`DB_PASS`, `DB_NAME` инициализируют PostgreSQL только при создании пустого тома
и подставляются в URL без кодирования: не используйте в них `@ : / ? # % $`.
Пул PostgreSQL: 10 открытых, 5 простаивающих соединений, срок жизни 5 минут.

## Makefile

| Цель | Действие |
| --- | --- |
| `make build` | Собрать `bin/ledger`, `bin/ledger-http`, `bin/auth`, `bin/gateway` |
| `make test` | `go test ./...` в `ledger/`, `auth/` и `gateway/` |
| `make vet` | `gofmt -l` и `go vet ./...` во всех модулях |
| `make proto-tools` | Установить `protoc-gen-go` и `protoc-gen-go-grpc` |
| `make proto` | Сгенерировать код из `proto/` во все модули |
| `make migrate-up` | Поднять `db` и `redis`, применить миграции Goose Ledger и Auth для `DATABASE_URL`, показать статус |
| `make migrate-down` / `make migrate-down-auth` | Откатить последнюю миграцию Ledger / Auth |
| `make migrate-status` | Статус миграций Ledger и Auth |
| `make compose-up` / `make compose-down` | Собрать и поднять стенд с ожиданием healthcheck / остановить и удалить контейнеры, включая туннель (том сохраняется) |
| `make tunnel-up` / `make tunnel-url` / `make tunnel-down` | Открыть временный публичный HTTPS-адрес Gateway (Cloudflare quick tunnel) и вывести его / показать адрес / закрыть |
| `make sheets-test` | Тесты Apps Script из `sheets/` в Node.js; с `LEDGER_SHEETS_TEST_URL` — ещё и против настоящего Gateway |
| `make logs` | Поток логов `gateway`, `ledger`, `auth`, `db` |
| `make ps` | Состояние контейнеров |
| `make run-ledger` / `make run-auth` / `make run-gateway` | Запустить сервис на хосте через `go run` с переменными из `.env` |

Goose v3.21.1 запускается через `go run` (только драйвер PostgreSQL), установка
не нужна; установленный бинарь подключается так: `make migrate-up GOOSE=goose`.

## Docker Compose

| Сервис | Образ | Порт на хосте | Назначение |
| --- | --- | --- | --- |
| `db` | `postgres:17-alpine` | `127.0.0.1:${DB_PORT}` | PostgreSQL, том `postgres_data`, healthcheck `pg_isready` |
| `migrate` | `./ledger`, этап `migrate` | — | `goose -dir /migrations postgres "$DATABASE_URL" up`, затем выход с кодом 0 |
| `ledger` | `./ledger` | — | gRPC :50051 только в сети Compose, `REDIS_ADDR=redis:6379`, healthcheck `./ledger healthcheck` |
| `auth-migrate` | `./auth`, этап `migrate` | — | `goose -table auth_goose_db_version -dir /migrations postgres "$DATABASE_URL" up`, затем выход с кодом 0 |
| `auth` | `./auth` | — | gRPC :50052 только в сети Compose, `JWT_SECRET`, `JWT_TTL`, healthcheck `./auth healthcheck` |
| `gateway` | `./gateway` | `${GATEWAY_PORT}:8080` | HTTP API, `LEDGER_ADDR=ledger:50051`, `AUTH_ADDR=auth:50052`, `JWT_SECRET`, healthcheck `wget -qO- http://localhost:8080/ready` |
| `redis` | `redis:7-alpine` | `127.0.0.1:${REDIS_PORT}` | Кеш отчёта Ledger, том `redis_data`, healthcheck `redis-cli ping` |
| `tunnel` | `cloudflare/cloudflared:2026.12.0` | — | Только профиль `tunnel` (`make tunnel-up`): публичный адрес `https://….trycloudflare.com` для `gateway:8080`, ждёт `healthy` у `gateway` |

Порядок старта задают `depends_on`: `migrate` и `auth-migrate` ждут `healthy` у `db`,
`ledger` — `db`, `redis` и успешного завершения `migrate`, `auth` — `db` и `auth-migrate`,
`gateway` — `db` и `healthy` у `ledger` и `auth`. Если миграция не применилась,
соответствующий сервис не стартует. Приложения работают с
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
docker compose up -d --build auth        # 3. Auth (сервис auth-migrate выполнится перед ним)
docker compose logs auth                 #    Auth gRPC server listening on 0.0.0.0:50052, token lifetime 24h0m0s
docker compose up -d --build gateway     # 4. Gateway
docker compose logs gateway              #    Gateway connected to Ledger gRPC at LEDGER_ADDR=ledger:50051
                                         #    Gateway connected to Auth gRPC at AUTH_ADDR=auth:50052
docker compose ps                        #    db, ledger, auth, gateway — (healthy); migrate, auth-migrate — Exited (0)
```

Каждый gRPC-вызов виден в логе Ledger или Auth:
`grpc method=/ledger.v1.LedgerService/AddTransaction code=OK duration=…`,
`grpc method=/auth.v1.AuthService/Login code=Unauthenticated duration=…`;
каждый HTTP-запрос — в логе Gateway: `method=POST path=/api/transactions duration=…`.
Данные PostgreSQL переживают `make compose-down`; `docker compose down -v` удаляет
и том — после этого `make compose-up` создаст пустую базу и применит миграции.

## Проверка эндпоинтов

Категория должна быть новой: данные сохраняются между запусками. Прикладные
эндпоинты требуют токен: получите его, как в разделе
[Аутентификация](#аутентификация-auth-и-jwt), в переменную `TOKEN`.

```sh
curl -i http://localhost:8080/ping
curl -i http://localhost:8080/ready
AUTH="Authorization: Bearer $TOKEN"
curl -i -X POST http://localhost:8080/api/budgets -H "$AUTH" \
  -H 'Content-Type: application/json' -d '{"category":"grpc-еда","limit":500}'
curl -i http://localhost:8080/api/budgets -H "$AUTH"
curl -i -X POST http://localhost:8080/api/transactions -H "$AUTH" \
  -H 'Content-Type: application/json' \
  -d '{"amount":450,"category":"grpc-еда","description":"ланч","date":"2026-11-06"}'
curl -i http://localhost:8080/api/transactions -H "$AUTH"
curl -i 'http://localhost:8080/api/reports/summary?from=2026-11-01&to=2026-11-30' -H "$AUTH"
curl -i -X POST 'http://localhost:8080/api/transactions/bulk?workers=2' -H "$AUTH" \
  -H 'Content-Type: application/json' \
  -d '[{"amount":30,"category":"grpc-еда","date":"2026-11-07"},{"amount":0,"category":"grpc-еда","date":"2026-11-07"},{"amount":100,"category":"grpc-еда","date":"2026-11-08"}]'
curl -i http://localhost:8080/api/transactions/export.csv -H "$AUTH"
docker compose exec db psql -U postgres -d cashapp -c 'TABLE budgets; TABLE expenses;'
```

Ожидаются: `200` `"pong"`; `200` `{"status":"ready"}`; `201`; `200` со списком
бюджетов; `201` с назначенным `id`; `200` со списком транзакций; `200` с
`{"category":"grpc-еда","amount":450,"limit":500,"budget_percent":90}` среди категорий;
`200` и
`{"accepted":1,"rejected":2,"errors":[{"index":1,"error":"transaction amount must be a positive finite number"},{"index":2,"error":"budget exceeded"}]}`;
`200` с CSV. Строки видны в таблицах `budgets` и `expenses`.

Коды ошибок:

```sh
# 401 — нет токена
curl -i http://localhost:8080/api/transactions
# 409 — превышение бюджета
curl -i -X POST http://localhost:8080/api/transactions -H "$AUTH" \
  -H 'Content-Type: application/json' -d '{"amount":100,"category":"grpc-еда","date":"2026-11-09"}'
# 400 — валидация в Ledger (InvalidArgument) и ошибка JSON в Gateway
curl -i -X POST http://localhost:8080/api/transactions -H "$AUTH" \
  -H 'Content-Type: application/json' -d '{"amount":0,"category":"grpc-еда","date":"2026-11-06"}'
curl -i -X POST http://localhost:8080/api/transactions -H "$AUTH" \
  -H 'Content-Type: application/json' -d '{"amount":10,"category":"grpc-еда","date":"06.11.2026"}'
curl -i -X POST http://localhost:8080/api/transactions -H "$AUTH" \
  -H 'Content-Type: application/json' -d '{"amount":"x"}'
curl -i 'http://localhost:8080/api/reports/summary?from=2026-11-30&to=2026-11-01' -H "$AUTH"
# 504 — запрос дольше REQUEST_TIMEOUT: таблица заблокирована на 4 секунды
docker compose exec -T db psql -U postgres -d cashapp \
  -c 'BEGIN; LOCK TABLE expenses IN ACCESS EXCLUSIVE MODE; SELECT pg_sleep(4); ROLLBACK;' &
sleep 1; curl -i http://localhost:8080/api/transactions -H "$AUTH"; wait
# 500 и 503 — Ledger остановлен
docker compose stop ledger
sleep 25; curl -i http://localhost:8080/api/budgets -H "$AUTH"; curl -i http://localhost:8080/ready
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
восстанавливается само, и `/ready` снова возвращает `200`. С Auth так же:
при остановленном `auth` логин и регистрация отвечают `504`, затем `500`, `/ready` —
`503 {"error":"auth is not ready"}`, а уже выданные токены продолжают работать.

## Готовность и корректное завершение

- `GET /ping` — liveness: `200` и `"pong"`, Ledger не вызывается.
- `GET /ready` — readiness: Gateway параллельно вызывает стандартные gRPC
  health-сервисы Ledger и Auth (`grpc.health.v1.Health/Check` для
  `ledger.v1.LedgerService` и `auth.v1.AuthService`) с общим таймаутом 1 секунда.
  Оба `SERVING` → `200 {"status":"ready"}`, иначе `503 {"error":"ledger is not ready"}`
  или `503 {"error":"auth is not ready"}` с причиной в логе. Healthcheck Compose
  у `gateway` проверяет именно `/ready`.
- Ledger и Auth сообщают `SERVING` после подключения к PostgreSQL и проверки схемы.
  `ledger healthcheck` и `auth healthcheck` (healthcheck контейнеров) запрашивают
  тот же статус по `127.0.0.1:$LEDGER_GRPC_PORT` и `127.0.0.1:$AUTH_GRPC_PORT`.
- При старте Gateway проверяет здоровье Ledger и Auth и пишет в лог результат.
  Недоступный сервис не мешает запуску: соединения устанавливаются лениво
  и восстанавливаются автоматически, `/ready` отвечает `503`, пока оба не готовы.
- По `SIGTERM`/`SIGINT` (`docker compose stop`, `Ctrl+C`) Ledger и Auth переводят
  health в `NOT_SERVING`, перестают принимать вызовы и ждут активные
  (`GracefulStop`) не дольше `SHUTDOWN_TIMEOUT`, затем прерывают оставшиеся
  и закрывают пул PostgreSQL. Gateway закрывает слушатель, дожидается активных
  HTTP-запросов (`http.Server.Shutdown`) с тем же лимитом и закрывает
  gRPC-соединения. Все процессы пишут в лог начало и конец остановки.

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
сохраняет положительные конечные `float64` без округления до копеек; существующие
даты остаются в формате `YYYY-MM-DD`. Раньше Gateway принимал и пустые или
произвольные даты — такие строки остаются в таблице и читаются без изменений,
новые транзакции без корректной даты Ledger отклоняет. Для строк с NUL (`\u0000`) репозиторий обратимо
экранирует NUL и обратные слеши.

Откат последней миграции — `make migrate-down`, всех миграций —
`goose -dir ./ledger/migrations postgres "$DATABASE_URL" down-to 0`.
Откат миграции 3 сначала проверяет все значения и отказывается от преобразования,
если дата или сумма не представимы в прежних `DATE` и `NUMERIC(14,2)` без потери
или строка содержит NUL. Откат миграций 1–2 удаляет таблицы вместе с данными.
После отката выполните `make migrate-up`: Ledger требует схему миграции 3.

Миграции Auth лежат в `auth/migrations/` (`00001_users.sql` — таблица `users`:
уникальный нормализованный `username`, хеш bcrypt, `created_at`). Они применяются
к той же базе, но хранят историю версий в отдельной таблице `auth_goose_db_version`,
поэтому номера версий Ledger и Auth не пересекаются:

```sh
goose -table auth_goose_db_version -dir ./auth/migrations postgres "$DATABASE_URL" up
goose -table auth_goose_db_version -dir ./auth/migrations postgres "$DATABASE_URL" status
```

`make migrate-up` применяет обе цепочки, в Compose это делают `migrate` и `auth-migrate`.
Откат — `make migrate-down-auth`: `Down` удаляет таблицу `users` вместе со всеми
учётными записями (выданные токены при этом остаются действительными до `exp`);
после отката выполните `make migrate-up` — Auth без таблицы не стартует.

## Запуск на хосте без контейнеров приложений

```sh
cp .env.example .env # и задать JWT_SECRET
make migrate-up      # PostgreSQL в Compose + миграции Ledger и Auth
make run-ledger      # терминал 1: gRPC на 0.0.0.0:50051
make run-auth        # терминал 2: gRPC на 0.0.0.0:50052
make run-gateway     # терминал 3: HTTP на :8080, LEDGER_ADDR=localhost:50051, AUTH_ADDR=localhost:50052
```

Контейнер `gateway` тоже занимает порт 8080: перед `make run-gateway` выполните
`docker compose stop gateway` или задайте другой `GATEWAY_ADDR`. Процессы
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

`GET /api/reports/summary?from=YYYY-MM-DD&to=YYYY-MM-DD` возвращает траты
по категориям за период (обе границы включаются), общий итог и выполнение бюджета:

```json
{"from":"2026-11-01","to":"2026-11-30","total":1239.5,"categories":[
  {"category":"еда","amount":450.5,"limit":500,"budget_percent":90.1},
  {"category":"книги","amount":0,"limit":1000,"budget_percent":0},
  {"category":"транспорт","amount":789}]}
```

- `total` — сумма всех расходов за период; категории упорядочены по названию.
- В отчёт входят категории с расходами за период и все категории с бюджетом
  (без расходов — `amount: 0`).
- `limit` — лимит бюджета, `budget_percent` — какая доля лимита потрачена за период,
  `amount / limit * 100`, округлено до сотых; у категорий без бюджета этих полей нет.
  Бюджет в Ledger один на всю историю категории (проверка при добавлении траты учитывает
  все расходы), а процент в отчёте считается по расходам выбранного периода.
- Некорректная или отсутствующая дата — `400` от Gateway, `from > to` — `400`
  от Ledger (`InvalidArgument`). Учитываются только расходы с корректной датой
  `YYYY-MM-DD`; старые строки с пустой или произвольной датой остаются в истории
  и в проверке бюджета.

Ledger (`GetReportSummary`) получает категории за период и запускает отдельную
горутину с `QueryRowContext` для суммы каждой категории; `sync.WaitGroup` ждёт всех,
результаты пишутся в отдельные элементы среза и складываются как точные десятичные
значения после `Wait()`. Ошибка отменяет остальных работников. Heartbeat с
`time.Ticker` пишет лог каждые 400 мс и останавливается до возврата.

### Кеш отчёта в Redis

Ledger кеширует суммы по категориям за период в Redis по ключу
`report:summary:<from>:<to>:g<поколение>` (JSON, TTL 30 секунд). Бюджеты к отчёту
добавляются при каждом запросе, поэтому изменённый лимит виден сразу.

Новая трата тоже видна в следующем же отчёте. После каждой записи трат (одиночной
или пакетного импорта) Ledger увеличивает счётчик `report:summary:generation`
(`INCR`, один раз на запрос). Отчёт читает поколение до PostgreSQL и ищет только
ключ текущего поколения; суммы, сохранённые до записи, больше не читаются
и истекают по TTL. Отклонённая трата (`400`, `409`) кеш не сбрасывает. Так кеш
работает и для нескольких экземпляров Ledger с общим Redis. Если Redis не ответил
при сбросе, трата всё равно сохраняется, в логе — `report cache invalidation … failed`,
и отчёт может отставать не дольше TTL.

```sh
REPORT='http://localhost:8080/api/reports/summary?from=2026-11-01&to=2026-11-30'
curl -s "$REPORT" -H "$AUTH" >/dev/null
curl -s "$REPORT" -H "$AUTH" >/dev/null
curl -s -X POST http://localhost:8080/api/transactions -H "$AUTH" \
  -H 'Content-Type: application/json' -d '{"amount":30,"category":"grpc-транспорт","date":"2026-11-20"}' >/dev/null
curl -s "$REPORT" -H "$AUTH"
docker compose logs ledger | grep 'report cache'
docker compose exec redis redis-cli get report:summary:generation
docker compose exec redis redis-cli --scan --pattern 'report:summary:2026-11-01:2026-11-30:*'
```

В логе ожидаются `report cache miss key=report:summary:2026-11-01:2026-11-30:g<N>`,
затем `report cache hit …:g<N>`, `report cache invalidated after expense: generation=<N+1>`
и `report cache miss …:g<N+1>`: третий отчёт уже содержит `grpc-транспорт` с суммой 30.
`redis-cli` показывает текущее поколение и ключи отчёта за период; `ttl <ключ>`
даёт оставшееся время жизни в секундах. Сбой Redis во время работы логируется,
отчёт считается по PostgreSQL. Без `REDIS_ADDR` (например, `make run-ledger`
с пустым значением) Ledger пишет `Ledger report cache disabled` и работает без кеша.

## Экспорт в CSV

`GET /api/transactions/export.csv` (с токеном) возвращает все транзакции в порядке
добавления: `Content-Type: text/csv; charset=utf-8`,
`Content-Disposition: attachment; filename="transactions.csv"`.

```sh
curl -s http://localhost:8080/api/transactions/export.csv -H "$AUTH" -o transactions.csv
```

```text
id,date,category,amount,description
1,2026-11-06,grpc-еда,450,ланч
2,2026-11-07,grpc-еда,30,"с запятой, в кавычках"
```

Файл формирует Ledger (`ExportTransactionsCSV`): кодировка UTF-8 без BOM,
разделитель — запятая, поля с запятыми и кавычками экранируются по RFC 4180,
суммы — без экспоненты. Файл открывается в Google Таблицах
(«Файл → Импорт») и в LibreOffice; в Excel укажите кодировку UTF-8 при импорте.
Ошибки — в обычном JSON-формате (`401`, `500`, `504`).

## Пакетный импорт транзакций

`POST /api/transactions/bulk` принимает JSON-массив транзакций в формате
одиночного POST (`date` обязательна, `description` — нет, `id` игнорируется).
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

## Google Таблицы (Apps Script)

Google Таблица — интерфейс пользователя. Траты и бюджеты вносятся прямо в листы,
скрипт [sheets/Code.gs](sheets/Code.gs) отправляет их в HTTP API Gateway с токеном
JWT, а отчёт и выгрузку CSV записывает обратно в листы. Скрипт выполняется
на серверах Google и не видит `localhost`, поэтому Gateway нужен публичный HTTPS-адрес.

### 1. Публичный адрес Gateway

```sh
make compose-up
make tunnel-up                      # Публичный адрес Gateway: https://<слова>.trycloudflare.com
curl https://<слова>.trycloudflare.com/ping   # "pong"
```

`make tunnel-up` запускает сервис `tunnel` (Cloudflare quick tunnel из профиля
`tunnel`). Учётная запись Cloudflare не нужна, но адрес меняется при каждом запуске
и доступность не гарантируется: это вариант для проверки. **Пока туннель открыт,
API доступен из интернета:** регистрация открыта, а траты и бюджеты общие для всех
пользователей. `make tunnel-url` показывает текущий адрес, `make tunnel-down`
закрывает его (`make compose-down` тоже). Постоянный адрес — развёртывание на ВМ
с HTTPS по [gateway/README_DEPLOY.md](gateway/README_DEPLOY.md).

Если cloudflared завершился с `quick tunnel provisioning failed with status 429`,
Cloudflare временно ограничил выдачу адресов: повторите `make tunnel-up` через
пару минут. Туннель подключается по HTTP/2 (`--protocol http2`), потому что QUIC
(UDP 7844) во многих сетях закрыт; ответ `530` сразу после запуска означает, что
подключение ещё устанавливается.

### 2. Скрипт в таблице

1. Создайте таблицу (`sheets.new`) и откройте «Расширения → Apps Script».
2. Замените содержимое `Code.gs` текстом [sheets/Code.gs](sheets/Code.gs).
3. В «Настройках проекта» включите «Показывать файл манифеста appsscript.json»
   и замените `appsscript.json` текстом [sheets/appsscript.json](sheets/appsscript.json).
   Манифест ограничивает права скрипта: текущая таблица, внешние запросы,
   диалоги и триггеры.
4. Сохраните проект и перезагрузите таблицу: появится меню **Ledger**.
5. «Ledger → Подключиться…»: адрес из `make tunnel-up`, логин и пароль; новому
   пользователю отметьте «зарегистрировать». При первом запуске Google попросит
   разрешения и предупредит, что приложение не проверено: это ваш собственный
   скрипт, продолжите через «Дополнительно» (Advanced). Скрипт хранит адрес и токен
   (24 часа) в свойствах вашего пользователя, пароль не сохраняется. Когда срок
   входа истечёт или адрес туннеля сменится, подключитесь снова.
6. «Ledger → Подготовить листы» создаёт «Траты», «Бюджеты» и «Отчёт» с заголовками.

### 3. Работа в таблице

| Действие | Что происходит | API |
| --- | --- | --- |
| Лист «Бюджеты» (Категория, Лимит) → «Отправить бюджеты» | Каждая заполненная строка задаёт лимит (upsert) | `POST /api/budgets` |
| Лист «Траты» (Дата, Категория, Описание, Сумма) → «Отправить новые траты» | Строки с пустым статусом или «✗» уходят по одной, до 20 одновременно | `POST /api/transactions` |
| «Включить автоотправку» | Триггер правки: трата уходит, как только заполнены дата, категория и сумма; бюджет — категория и лимит | те же |
| «Обновить отчёт» | Период из B1 и B2 листа «Отчёт» (пусто — текущий месяц); категории с лимитом, % бюджета и итогом | `GET /api/reports/summary` |
| «Выгрузить все траты (CSV)» | Лист «Выгрузка» со всеми тратами | `GET /api/transactions/export.csv` |

Колонку «Статус» заполняет скрипт:

- `✓ id 42`, `✓ лимит 500` — сохранено в Ledger;
- `✗ …` — точно не сохранено (ошибка данных `400`, превышен бюджет `409`, нет
  входа `401`, Ledger или туннель недоступны): исправьте строку, и она уйдёт снова;
- `? …` — ответа нет (`500`, `504`, обрыв связи), трата могла сохраниться:
  проверьте «Выгрузку», затем очистите статус, чтобы отправить строку повторно;
- `⚠ …` — отправленную трату изменили в таблице. Ledger не меняет и не удаляет
  сохранённые траты, в нём осталась прежняя версия.

Дата — ячейка с датой или текст `ГГГГ-ММ-ДД` (колонка показывает даты как
`yyyy-mm-dd`), сумма — число (`12,5` тоже подходит). Сумму удобно вводить последней:
при автоотправке строка уходит, когда она заполнена, а описание, введённое позже,
пометит строку «⚠». Текст из Ledger, который начинается с `=`, `+`, `-` или `@`,
записывается как текст, а не как формула: данные общие, и чужая категория
не должна выполняться в вашей таблице. Автоотправка работает от имени
пользователя, который её включил.

Запросы из таблицы видны в логе Gateway, новая трата сразу попадает в отчёт
(кеш сбрасывается при записи):

```sh
docker compose logs gateway | grep 'path=/api/'
```

### Тесты скрипта

`make sheets-test` (Node.js 18+) запускает `Code.gs` в эмуляции Apps Script
[sheets/test/gas.js](sheets/test/gas.js): меню, вход без сохранения пароля,
статусы на ответы `201/400/401/409/504` и обрыв связи, пакеты запросов,
автоотправку, отчёт и выгрузку без формул. Тот же набор с переменной
`LEDGER_SHEETS_TEST_URL` проходит сценарий таблицы против настоящего Gateway:
регистрация, бюджет, траты с отказами, отчёт с процентом бюджета, автоотправка
и выгрузка CSV.

```sh
make sheets-test
LEDGER_SHEETS_TEST_URL=http://localhost:8080 make sheets-test
```

## Необязательный HTTP Ledger

Прежний HTTP API Ledger сохранён как отдельная команда `ledger/cmd/ledger-http`
(порт `8081`, `LEDGER_HTTP_ADDR`). Он использует фабрику `app.NewReporting`:
строгую валидацию (обязательная дата `YYYY-MM-DD`, суммы до двух знаков и не более
`999999999999.99`), порядок расходов `date DESC, id DESC` и тот же кеш отчёта в Redis.
В стенд Compose он не входит; при одинаковом DSN данные общие с Gateway.

```sh
docker compose up -d --wait db redis
export REDIS_ADDR='localhost:6379'
(cd ledger && go run ./cmd/ledger-http)
curl -i 'http://localhost:8081/api/reports/summary?from=2026-11-01&to=2026-11-30'
curl -i 'http://localhost:8081/api/reports/summary?from=2026-11-01&to=2026-11-30'
```

Первый запрос пишет `cache miss` и сохраняет JSON по ключу
`report:summary:2026-11-01:2026-11-30:g<поколение>` с TTL 30 секунд, второй — `cache hit`.
Новая трата через этот API сбрасывает кеш так же, как через Gateway.
Формат ответа тот же, что у Gateway: `{"from":…,"to":…,"total":…,"categories":[…]}`.
Ошибка Redis во время работы логируется, отчёт считается по PostgreSQL.
Остальные маршруты и примеры — в [ledger/README.md](ledger/README.md).

## Проверки разработки

```sh
make vet                                  # gofmt -l . и go vet
make test                                 # go test ./... во всех модулях
make sheets-test                          # Apps Script в эмуляции (Node.js)
(cd ledger && go test -race ./...)
(cd auth && go test -race ./...)
(cd gateway && go test -race ./...)
```

- `ledger/internal/grpcapi/` проверяет gRPC-сервер через `bufconn` с настоящим
  `service.New` и репозиториями в памяти: бизнес-правила, коды и тексты ошибок,
  сохранность данных при отказах, распространение дедлайна, импорт, логи.
- `ledger/cmd/ledger/` проверяет конфигурацию, health и корректное завершение
  gRPC-сервера, `ledger healthcheck`.
- `auth/` проверяет правила логина и пароля (`domain/`), регистрацию и логин
  с bcrypt (`service/`), подпись токена (`internal/token/`), коды gRPC через
  `bufconn` с настоящим сервисом (`internal/grpcapi/`) и конфигурацию, health
  и остановку сервера (`cmd/auth/`).
- `gateway/internal/api/` проверяет трансляцию HTTP ↔ gRPC на управляемых
  фейковых gRPC-серверах Ledger и Auth: DTO, маппинг кодов в HTTP, отклонение JSON
  до вызова сервисов, передачу дедлайна, `/ready`, а также проверку JWT:
  отсутствующий, испорченный, просроченный токен, чужой секрет, `alg=none`,
  чужой `iss`. Бизнес-логику Gateway не содержит.

Интеграционные тесты требуют отдельной доступной PostgreSQL и Redis; без
переменных ниже они пропускаются. SQL-тесты изолируют данные отдельной схемой,
Redis-тесты используют собственные ключи в базах Redis 14 (`app`) и 15
(`internal/integration`), отдельно от стенда в базе 0:

```sh
docker compose up -d --wait db redis
export LEDGER_TEST_DATABASE_URL='postgres://postgres:postgres@localhost:5432/cashapp?sslmode=disable'
export LEDGER_TEST_REDIS_ADDR='localhost:6379'
export AUTH_TEST_DATABASE_URL="$LEDGER_TEST_DATABASE_URL"
(cd ledger && go test ./... -count=1)
(cd auth && go test ./... -count=1)
```

Тест репозитория Auth (`auth/internal/repository/pg/`) тоже создаёт собственную
схему, применяет `Up` миграций Auth и проверяет вставку, поиск, уникальность
логина при параллельной регистрации и ограничения таблицы.

Правила разработки — [AGENTS.md](AGENTS.md) и каталог [rules](rules/).
