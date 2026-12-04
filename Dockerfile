# syntax=docker/dockerfile:1

# ---- build ----
FROM golang:1.26-alpine AS build
WORKDIR /src

COPY go.mod go.sum ./
RUN --mount=type=cache,target=/go/pkg/mod go mod download

COPY . .
RUN --mount=type=cache,target=/go/pkg/mod \
    --mount=type=cache,target=/root/.cache/go-build \
    CGO_ENABLED=0 GOOS=linux go build -trimpath -ldflags="-s -w" -o /out/lechat-backend .

# ---- runtime ----
FROM alpine:3.22
RUN apk add --no-cache ca-certificates tzdata \
    && addgroup -S app && adduser -S -G app app

WORKDIR /app
COPY --from=build /out/lechat-backend /app/lechat-backend

# main.go panics when .env is missing. Configuration comes from the
# container environment; this empty file only satisfies godotenv.Load().
# logs/ is where utils.NewLogger writes the daily log files.
RUN touch /app/.env && mkdir -p /app/logs && chown -R app:app /app

# Version reported as service.version (OTel); .git is not in the build context.
ARG APP_VERSION=docker
ENV APP_VERSION=${APP_VERSION} \
    GIN_MODE=release \
    APP_PORT=8989

USER app
EXPOSE 8989
HEALTHCHECK --interval=15s --timeout=3s --start-period=10s --retries=3 \
    CMD wget -qO- "http://127.0.0.1:${APP_PORT}/health" >/dev/null || exit 1

ENTRYPOINT ["/app/lechat-backend"]
