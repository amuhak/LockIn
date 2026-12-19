# syntax=docker/dockerfile:1

FROM node:26-alpine AS ui-builder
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
ARG VERSION=dev
RUN CGO_ENABLED=0 go build -trimpath -ldflags="-s -w -X main.version=${VERSION}" -o /out/lockin ./cmd/lockin

FROM alpine:3.21
RUN apk add --no-cache ca-certificates tzdata \
  && addgroup -g 10001 -S lockin \
  && adduser -u 10001 -S -G lockin -h /data lockin \
  && mkdir -p /data/uploads \
  && chown -R lockin:lockin /data

COPY --from=go-builder /out/lockin /usr/local/bin/lockin

USER lockin
WORKDIR /data
ENV LOCKIN_DATA_DIR=/data
ENV LOCKIN_BIND=0.0.0.0
ENV LOCKIN_PORT=8080

VOLUME ["/data"]
EXPOSE 8080

HEALTHCHECK --interval=30s --timeout=5s --start-period=5s --retries=3 \
  CMD wget -qO- http://127.0.0.1:8080/healthz >/dev/null || exit 1

ENTRYPOINT ["/usr/local/bin/lockin"]
CMD ["serve", "--hosted"]
