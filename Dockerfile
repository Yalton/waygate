# syntax=docker/dockerfile:1

FROM golang:1.26-alpine AS builder

WORKDIR /src
RUN apk add --no-cache ca-certificates git

COPY go.mod go.sum ./
RUN go mod download

COPY cmd/ ./cmd/
COPY internal/ ./internal/

RUN CGO_ENABLED=0 GOOS=linux go build -trimpath -ldflags="-s -w" -o /out/waygate ./cmd/waygate

FROM alpine:3.21

RUN apk add --no-cache ca-certificates wget \
    && addgroup -S waygate \
    && adduser -S -G waygate -h /home/waygate waygate \
    && mkdir -p /data \
    && chown waygate:waygate /data

COPY --from=builder /out/waygate /usr/local/bin/waygate

USER waygate
WORKDIR /home/waygate

ENV WAYGATE_LISTEN=0.0.0.0:8900
ENV WAYGATE_CONFIG=/etc/waygate/waygate.yaml
ENV WAYGATE_STATE_FILE=/data/waygate-state.json

EXPOSE 8900

HEALTHCHECK --interval=30s --timeout=5s --start-period=5s --retries=3 \
    CMD wget -q -O /dev/null http://127.0.0.1:8900/healthz || exit 1

ENTRYPOINT ["/usr/local/bin/waygate"]
CMD ["serve", "--config", "/etc/waygate/waygate.yaml", "--listen", "0.0.0.0:8900"]
