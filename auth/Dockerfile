# Auth gRPC-сервер (порт 50052): регистрация, логин и выдача JWT. Этапы:
#   migrate — одноразовый образ Goose с миграциями (сервис auth-migrate в docker-compose.yml);
#   runner  — по умолчанию, бинарь cmd/auth.
#   docker build -t auth ./auth
#   docker build --target migrate -t auth-migrate ./auth
ARG GO_VERSION=1.24
ARG ALPINE_VERSION=3.22
ARG GOOSE_VERSION=v3.21.1

FROM golang:${GO_VERSION}-alpine AS builder
WORKDIR /src
# Слой зависимостей пересобирается только при изменении go.mod/go.sum.
COPY go.mod go.sum ./
RUN go mod download
COPY . .
RUN CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o /out/auth ./cmd/auth

FROM golang:${GO_VERSION}-alpine AS goose
ARG GOOSE_VERSION
# Только драйвер PostgreSQL: остальные исключены тегами сборки.
RUN CGO_ENABLED=0 go install -trimpath -ldflags="-s -w" \
    -tags='no_clickhouse no_libsql no_mssql no_mysql no_sqlite3 no_vertica no_ydb' \
    github.com/pressly/goose/v3/cmd/goose@${GOOSE_VERSION}

FROM alpine:${ALPINE_VERSION} AS migrate
RUN addgroup -S app && adduser -S -G app app
COPY --from=goose /go/bin/goose /usr/local/bin/goose
COPY migrations /migrations
USER app
# Auth хранит историю версий в своей таблице auth_goose_db_version: в той же БД
# таблица goose_db_version принадлежит миграциям Ledger.
# DATABASE_URL задаётся окружением; команда по умолчанию — up.
ENTRYPOINT ["sh", "-c", "exec goose -table auth_goose_db_version -dir /migrations postgres \"$DATABASE_URL\" \"$@\"", "goose"]
CMD ["up"]

FROM alpine:${ALPINE_VERSION} AS runner
RUN addgroup -S app && adduser -S -G app app
WORKDIR /app
COPY --from=builder /out/auth ./auth
USER app
EXPOSE 50052
ENTRYPOINT ["./auth"]
