# Ledger gRPC-сервер (порт 50051). Этапы:
#   migrate — одноразовый образ Goose с миграциями (сервис migrate в docker-compose.yml);
#   runner  — по умолчанию, бинарь cmd/ledger.
#   docker build -t ledger ./ledger
#   docker build --target migrate -t ledger-migrate ./ledger
ARG GO_VERSION=1.24
ARG ALPINE_VERSION=3.22
ARG GOOSE_VERSION=v3.21.1

FROM golang:${GO_VERSION}-alpine AS builder
WORKDIR /src
# Слой зависимостей пересобирается только при изменении go.mod/go.sum.
COPY go.mod go.sum ./
RUN go mod download
COPY . .
RUN CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o /out/ledger ./cmd/ledger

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
# DATABASE_URL задаётся окружением; команда по умолчанию — up.
ENTRYPOINT ["sh", "-c", "exec goose -dir /migrations postgres \"$DATABASE_URL\" \"$@\"", "goose"]
CMD ["up"]

FROM alpine:${ALPINE_VERSION} AS runner
RUN addgroup -S app && adduser -S -G app app
WORKDIR /app
COPY --from=builder /out/ledger ./ledger
USER app
EXPOSE 50051
ENTRYPOINT ["./ledger"]
