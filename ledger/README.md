# Ledger

Ledger — сервис учёта расходов на Go с PostgreSQL-репозиториями. Основной
процесс `cmd/ledger` — gRPC-сервер `LedgerService` (порт 50051), которым
пользуется Gateway; отчёт кешируется в Redis на 30 секунд и сбрасывается
при каждой записи трат. Необязательный
`cmd/ledger-http` сохраняет прежний HTTP API на порту 8081 с тем же кешем.
При запуске демонстрационные данные и `budgets.json` не загружаются.

## Слои и сборка

- `domain/` — `Budget`, `Transaction`, их `Validate()`, ошибки и контракты
  бюджетов, расходов, атомарной операции категории, отчёта и кэша.
- `service/` — `Service` для бюджетов/расходов и `ReportingService` для отчёта.
  Реализация валидирует сущности и проверяет накопительный бюджет через
  доменные интерфейсы; зависимости от SQL, pgx, Redis и gRPC отсутствуют.
  `ImportTransactions(ctx, transactions, workers)` обрабатывает пакет пулом
  воркеров (каналы `jobs`/`results`, `sync.WaitGroup`, коллектор с `atomic`)
  через тот же `CreateTransaction` и возвращает `ImportSummary`; при отмене —
  частичную сводку и ошибку с `ctx.Err()`.
- `internal/repository/pg/` — SQL-запросы, преобразование результатов и реализация
  `UnitOfWork` через SQL-транзакцию и блокировку категории. Правило бюджета
  остаётся в сервисе; обновление бюджета и добавление расхода используют ту же блокировку.
- `ledger/v1/` — код, сгенерированный `make proto` из `../proto/ledger/v1/ledger.proto`.
- `internal/grpcapi/` — `Server`, реализующий `LedgerServiceServer`: преобразует
  сообщения в доменные модели, вызывает сервис и переводит ошибки в коды gRPC;
  `LoggingInterceptor` пишет метод, код и длительность каждого вызова.
- `cmd/ledger/` — запуск gRPC-сервера и команда `ledger healthcheck`.
- `internal/db/` — чтение `DATABASE_URL`/`DB_*`, открытие пула и `PingContext`.
- `internal/cache/` — подключение Redis и реализация доменного контракта кэша.
- `app/` — сборка зависимостей, проверка подключения и схемы, освобождение ресурсов.
- `internal/httpapi/` и `cmd/ledger-http/` — необязательный HTTP Ledger.
- `internal/integration/` — сценарии с настоящими PostgreSQL, Redis и миграциями.
- `ledger.go` — прежнее хранилище в памяти, сохранённое для совместимости API и тестов.

Сервис зависит от домена; репозитории и кэш реализуют его контракты; фабрика
знает конкретные реализации и передаёт их сервису. Транспорты (gRPC и HTTP)
только преобразуют данные и ошибки и вызывают сервис.

`app.New(ctx)` возвращает `(service.ReportingService, closeFn, err)`, подключает
PostgreSQL и, если задан `REDIS_ADDR`, Redis для кеша отчёта (без него пишет
`Ledger report cache disabled`). Это вариант `service.New` для Gateway:
обязательная дата `YYYY-MM-DD`, необязательное `description`, любые положительные
конечные суммы без округления и порядок расходов `id ASC`. `cmd/ledger` использует
именно его. `app.NewReporting(ctx)` всегда подключает Redis и строгий
`service.NewStrict` для HTTP Ledger. Обе фабрики
передают контекст в проверку подключения, освобождают уже открытые ресурсы
при ошибке и не запускают миграции.

## gRPC-сервер

```sh
make migrate-up                       # из корня: PostgreSQL в Compose и миграции
make run-ledger                       # или: cd ledger && go run ./cmd/ledger
```

Сервер слушает `0.0.0.0:$LEDGER_GRPC_PORT` (по умолчанию `50051`) и пишет в лог
`Ledger connected to PostgreSQL`, `Ledger connected to Redis: report cache enabled`
и `Ledger gRPC server listening on 0.0.0.0:50051`.
Ошибка подключения, отсутствие миграций или неверная переменная окружения
завершают запуск с ненулевым кодом.

Ошибки сервиса переводятся в статусы gRPC:

| Ошибка сервиса | Код | Сообщение |
| --- | --- | --- |
| `ErrInvalidInput` / `domain.ValidationError` | `InvalidArgument` | текст ошибки, например `transaction amount must be a positive finite number` |
| `ErrBudgetExceeded` | `FailedPrecondition` | `budget exceeded` |
| `context.DeadlineExceeded` / `context.Canceled` или отменённый контекст вызова | `DeadlineExceeded` / `Canceled` | текст ошибки контекста |
| Прочие (SQL и т. п.) | `Internal` | `internal server error`, причина — в логе |

В `ImportTransactions` отклонённые элементы не ломают вызов: каждый попадает
в ответ с `index`, кодом из той же таблицы и сообщением. При дедлайне сервер
пишет в лог частичную сводку и возвращает `DeadlineExceeded`.

Вместе с `LedgerService` регистрируется стандартный health-сервис
`grpc.health.v1.Health`: статус `SERVING` для `""` и `ledger.v1.LedgerService`.
Успешные health-проверки не логируются. `ledger healthcheck` проверяет статус
локального сервера и служит healthcheck-ом контейнера. По `SIGTERM`/`SIGINT`
сервер переводит health в `NOT_SERVING`, вызывает `GracefulStop` и ждёт активные
вызовы не дольше `SHUTDOWN_TIMEOUT` (по умолчанию `5s`), затем `Stop`; после
этого закрывается пул PostgreSQL.

`DATABASE_URL` имеет приоритет. Без него DSN собирается из `DB_HOST=localhost`,
`DB_PORT=5432`, `DB_USER=postgres`, `DB_PASS=postgres`, `DB_NAME=cashapp`
с `sslmode=disable`. Пул PostgreSQL: 10 открытых, 5 простаивающих соединений,
время жизни 5 минут.

## Docker-образ

`Dockerfile` содержит этапы `builder` (`golang:1.24-alpine`, статический бинарь
`./cmd/ledger`), `goose` (Goose v3.21.1 только с драйвером PostgreSQL),
`migrate` (Goose и каталог `migrations`) и `runner` (`alpine:3.22`, порт 50051,
пользователь `app`). Этап по умолчанию — `runner`:

```sh
docker build -t ledger ./ledger
docker build --target migrate -t ledger-migrate ./ledger
```

В `docker-compose.yml` сервис `migrate` применяет миграции к базе `db`, после
чего стартует `ledger` с `DATABASE_URL` на хост `db`; порт 50051 доступен только
внутри сети Compose.

## Миграции

Миграции 1–2 создают таблицы и индекс, миграция
`00003_gateway_compatibility.sql` меняет денежные поля на `NUMERIC` без заданных
точности и масштаба, дату — на `TEXT`. Благодаря этому Gateway сохраняет
положительные конечные `float64` без округления и любые строковые даты,
включая пустую. Существующие даты переходят в текст `YYYY-MM-DD`.
Репозиторий обратимо экранирует NUL и обратные слеши внутри текстовых столбцов.
Фабрика проверяет не только наличие таблиц, но и совместимость типов миграции 3.

Применение и откат из корня репозитория — `make migrate-up`, `make migrate-down`
или Goose напрямую: `goose -dir ./ledger/migrations postgres "$DATABASE_URL" up|down`.
Откат миграции 3 отказывается менять схему, если значение нельзя вернуть
в `NUMERIC(14,2)` или `DATE` без потери данных, либо текст содержит NUL.
`down-to 0` откатывает все три миграции и удаляет таблицы и данные; перед
следующим запуском повторите `up`.

## HTTP Ledger (необязательно)

```sh
docker compose up -d --wait db redis   # из корня репозитория
export DATABASE_URL='postgres://postgres:postgres@localhost:5432/cashapp?sslmode=disable'
export REDIS_ADDR='localhost:6379'
cd ledger && go run ./cmd/ledger-http
```

По умолчанию HTTP слушает `:8081`; адрес меняется через `LEDGER_HTTP_ADDR`
(до перехода на gRPC переменная называлась `LEDGER_ADDR`, теперь это адрес
Ledger для Gateway). Значения Redis по умолчанию: `REDIS_ADDR=localhost:6379`,
`REDIS_DB=0`, `REDIS_PASSWORD` пустой. Для новой базы:

```sh
curl -i -X POST http://localhost:8081/api/budgets \
  -H 'Content-Type: application/json' -d '{"category":"еда","limit":500}'
curl -i -X POST http://localhost:8081/api/transactions \
  -H 'Content-Type: application/json' \
  -d '{"amount":450,"category":"еда","description":"ланч","date":"2026-11-06"}'
curl -i -X POST http://localhost:8081/api/transactions \
  -H 'Content-Type: application/json' \
  -d '{"amount":100,"category":"еда","date":"2026-11-06"}'
curl -i http://localhost:8081/api/budgets
curl -i http://localhost:8081/api/transactions
curl -i 'http://localhost:8081/api/reports/summary?from=2026-11-01&to=2026-11-30'
curl -i 'http://localhost:8081/api/reports/summary?from=2026-11-01&to=2026-11-30'
```

Первые два POST дают `201`; превышение — `409` без вставки. Сервис `NewStrict`
требует дату `YYYY-MM-DD`, суммы положительные, до двух десятичных знаков
и не более `999999999999.99`. Транзакции возвращаются по `date DESC, id DESC`,
бюджеты — по категории. Первый запрос отчёта при пустом кэше пишет `cache miss`,
следующий в течение 30 секунд — `cache hit`; ключ
`report:summary:2026-11-01:2026-11-30:g<поколение>`, значение — JSON. Новая трата
или импорт увеличивает `report:summary:generation` (в логе
`report cache invalidated after expense: generation=…`), и следующий отчёт снова
читает PostgreSQL. Ошибка Redis во время работы логируется, отчёт считается через
PostgreSQL. При одинаковом DSN данные общие с gRPC-сервером.

## Отчёт

Отчёт учитывает обе границы интервала и только записи с корректной датой
`YYYY-MM-DD`. Старые расходы без даты или с произвольной датой (сохранённые
до появления проверки даты) в отчёт по датам не входят, но учитываются в бюджете.
В отчёт входят итог `total` и категории с расходами за период и с бюджетом;
у категорий с бюджетом есть `limit` и `budget_percent` — доля лимита, потраченная
за период, в процентах с округлением до сотых. Кешируются только суммы за период,
бюджеты добавляются при каждом запросе. Поколение кеша читается до PostgreSQL:
суммы, прочитанные до параллельной записи, сохраняются под старым поколением
и следующему отчёту не попадаются. Сервис получает категории за период
и параллельно считает каждую через отдельную горутину и `QueryRowContext`;
`sync.WaitGroup` ожидает всех работников, результаты объединяются после ожидания,
суммы складываются как точные десятичные значения. Ошибка SQL отменяет
остальные вычисления, частичный отчёт не возвращается.

`ExportTransactionsCSV` пишет все транзакции в CSV
(`id,date,category,amount,description`) в порядке `ListTransactions` через
`encoding/csv`; gRPC-сервер возвращает файл одним сообщением `CSVFile`. Heartbeat с `time.Ticker`
каждые 400 мс пишет короткий лог и завершается до возврата. Контекст вызова
(с дедлайном из Gateway) передаётся во все SQL-операции.

[Общий README](../README.md) описывает стенд, переменные окружения, Makefile
и интеграционные тесты. В каталоге `ledger/` обычные проверки запускаются так:

```sh
go test ./...
go vet ./...
```
