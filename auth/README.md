# Auth

gRPC-сервис регистрации и логина (порт 50052). Хранит пользователей в таблице
`users` PostgreSQL (только хеш bcrypt) и выдаёт access-токены JWT, которые Gateway
проверяет на прикладных эндпоинтах. Контракт — `proto/auth/v1/auth.proto`,
сгенерированный код — `auth/v1/` (пакет `authv1`). Модуль не зависит от Ledger
и Gateway.

## Устройство

Слои направлены к домену, как в Ledger:

- `domain/` — `User`, нормализация и правила логина (3–64 символа: буквы, цифры,
  `. _ - @ +`; нижний регистр без пробелов по краям) и пароля (8–72 байта, предел
  bcrypt), ошибки `ErrInvalidInput`, `ErrUserExists`, `ErrInvalidCredentials`
  и контракт `UserRepository`. Не зависит от gRPC, SQL, bcrypt и JWT.
- `service/` — `Register` (валидация, хеш bcrypt, сохранение) и `Login` (поиск,
  сравнение пароля, выдача токена через интерфейс `TokenIssuer`). Неизвестный логин
  и неверный пароль дают одну ошибку `ErrInvalidCredentials`; для неизвестного
  логина пароль сравнивается с заранее созданным хешем, чтобы время ответа
  не выдавало существование пользователя. Ошибки хранилища не маскируются
  под неверные учётные данные.
- `internal/token/` — `HS256Issuer`: JWT с `iss=ledger-auth`, `sub` = ID пользователя,
  `username`, `iat`, `exp` (`JWT_TTL`); секрет не короче 32 байт.
- `internal/repository/pg/` — `Users` поверх `database/sql` и pgx; нарушение
  уникальности (`23505`) превращается в `ErrUserExists`, поэтому одновременные
  регистрации одного логина создают одного пользователя.
- `internal/db/` — пул PostgreSQL по `DATABASE_URL` с `PingContext` и проверкой схемы.
- `internal/grpcapi/` — `AuthServiceServer`: `InvalidArgument`, `AlreadyExists`,
  `Unauthenticated`, `DeadlineExceeded`/`Canceled`, остальное — `Internal` с причиной
  только в логе. Интерсептор логирует метод, код и длительность, но не запросы
  (в них пароли).
- `cmd/auth/` — чтение env, сборка зависимостей, gRPC-сервер с health-сервисом
  (`auth.v1.AuthService`), корректная остановка и команда `auth healthcheck`.
- `migrations/` — Goose; история версий в таблице `auth_goose_db_version`.

## Переменные окружения

| Переменная | По умолчанию | Назначение |
| --- | --- | --- |
| `DATABASE_URL` | обязательна | DSN PostgreSQL |
| `JWT_SECRET` | обязателен | Секрет HS256 не короче 32 байт, общий с Gateway (`openssl rand -hex 32`) |
| `JWT_TTL` | `24h` | Срок действия токена |
| `AUTH_GRPC_PORT` | `50052` | Порт gRPC-сервера на `0.0.0.0` |
| `SHUTDOWN_TIMEOUT` | `5s` | Ожидание активных вызовов при остановке |

## Запуск и проверки

```sh
make migrate-up                 # из корня: миграции Ledger и Auth
make run-auth                   # gRPC на 0.0.0.0:50052 с переменными из .env
docker build -t auth ./auth     # образ; этап migrate — образ Goose с миграциями
```

Из каталога `auth/`:

```sh
go test ./...
go vet ./...
go test -race ./...
AUTH_TEST_DATABASE_URL='postgres://postgres:postgres@localhost:5432/cashapp?sslmode=disable' \
  go test ./internal/repository/pg/ -count=1
```

HTTP-эндпоинты `/api/auth/register` и `/api/auth/login`, формат ответов и пример
вызова защищённого API — в [общем README](../README.md#аутентификация-auth-и-jwt).
