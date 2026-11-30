# Gateway — HTTP API на порту 8080, gRPC-клиент Ledger (LEDGER_ADDR).
# Сгенерированный код ledger/v1 лежит в модуле, соседний модуль сборке не нужен:
#   docker build -t gateway ./gateway
ARG GO_VERSION=1.24
ARG ALPINE_VERSION=3.22

FROM golang:${GO_VERSION}-alpine AS builder
WORKDIR /src
# Слой зависимостей пересобирается только при изменении go.mod/go.sum.
COPY go.mod go.sum ./
RUN go mod download
COPY . .
RUN CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o /out/gateway .

FROM alpine:${ALPINE_VERSION} AS runner
RUN addgroup -S app && adduser -S -G app app
WORKDIR /app
COPY --from=builder /out/gateway ./gateway
USER app
EXPOSE 8080
ENTRYPOINT ["./gateway"]
