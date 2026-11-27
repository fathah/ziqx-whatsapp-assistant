# syntax=docker/dockerfile:1
FROM golang:1.26-bookworm AS build
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY cmd ./cmd
COPY internal ./internal
RUN --mount=type=cache,target=/root/.cache/go-build CGO_ENABLED=1 go build -trimpath -ldflags="-s -w" -o /out/assistant ./cmd/assistant

FROM debian:bookworm-slim
RUN apt-get update \
    && apt-get install -y --no-install-recommends ca-certificates tzdata \
    && rm -rf /var/lib/apt/lists/* \
    && install -d -m 0700 -o 10001 -g 10001 /var/lib/ziqxy
COPY --from=build /out/assistant /usr/local/bin/assistant
USER 10001:10001
ENV DATA_DIR=/var/lib/ziqxy \
    ADMIN_LISTEN=0.0.0.0:8080 \
    AUTH_API_LISTEN=0.0.0.0:8081 \
    WEBHOOK_LISTEN=0.0.0.0:8082
EXPOSE 8080 8081 8082
ENTRYPOINT ["/usr/local/bin/assistant"]
