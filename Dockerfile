# Stage 1: Build Vue 3 SPA
FROM node:22-bookworm-slim AS web-builder
WORKDIR /src
COPY package.json package-lock.json ./
RUN npm ci
COPY web ./web
RUN npm run web:build

# Stage 2: Build Go + DuckDB + SQLite single binary (CGO required for duckdb-go)
FROM golang:1.26-bookworm AS go-builder
RUN apt-get update && apt-get install -y --no-install-recommends build-essential && rm -rf /var/lib/apt/lists/*
WORKDIR /src/backend
COPY backend/go.mod backend/go.sum ./
RUN go mod download
COPY backend ./
RUN CGO_ENABLED=1 go build -o /out/hi-stock-server ./cmd/server

# Stage 3: Minimal runtime image
FROM debian:bookworm-slim
RUN apt-get update && apt-get install -y --no-install-recommends ca-certificates tzdata wget && rm -rf /var/lib/apt/lists/*
ENV TZ=Asia/Shanghai
WORKDIR /app
COPY --from=go-builder /out/hi-stock-server /app/hi-stock-server
COPY --from=web-builder /src/web/dist /app/public/app
RUN mkdir -p /app/data

EXPOSE 8899
ENTRYPOINT ["/app/hi-stock-server"]
CMD ["-addr", "0.0.0.0:8899", "-data", "/app/data", "-static", "/app/public/app", "-cron=false"]
