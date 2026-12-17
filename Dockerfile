# syntax=docker/dockerfile:1

FROM node:22-alpine AS ui-builder
WORKDIR /app
COPY package.json package-lock.json ./
RUN npm ci
COPY scripts ./scripts
COPY ui ./ui
RUN npm run build:ui

FROM golang:1.26-alpine AS go-builder
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY cmd ./cmd
COPY internal ./internal
COPY ui/embed.go ./ui/embed.go
COPY ui/index.html ui/tokens.css ui/style.css ui/app.js ./ui/
COPY --from=ui-builder /app/ui/dist ./ui/dist
RUN CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o /out/grind ./cmd/grind

FROM alpine:3.21
RUN apk add --no-cache ca-certificates tzdata \
  && addgroup -g 10001 -S grind \
  && adduser -u 10001 -S -G grind -h /data grind \
  && mkdir -p /data/uploads \
  && chown -R grind:grind /data

COPY --from=go-builder /out/grind /usr/local/bin/grind

USER grind
WORKDIR /data
ENV GRIND_DATA_DIR=/data
ENV GRIND_BIND=0.0.0.0
ENV GRIND_PORT=8080

VOLUME ["/data"]
EXPOSE 8080

HEALTHCHECK --interval=30s --timeout=5s --start-period=5s --retries=3 \
  CMD wget -qO- http://127.0.0.1:8080/healthz >/dev/null || exit 1

ENTRYPOINT ["/usr/local/bin/grind"]
CMD ["serve", "--hosted"]
