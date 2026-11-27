# Stage 1: Build statically linked Go binary
FROM golang:1.22-alpine AS builder

WORKDIR /src
COPY go.mod ./
COPY cmd/ ./cmd/
COPY internal/ ./internal/

RUN CGO_ENABLED=0 GOOS=linux go build -trimpath -ldflags="-s -w" -o /out/magneticflux ./cmd/provider

# Stage 2: Minimal runtime image with CA certificates
FROM alpine:3.20

RUN apk --no-cache add ca-certificates tzdata && \
    addgroup -S compass && adduser -S -G compass compass

WORKDIR /app
COPY --from=builder /out/magneticflux /usr/local/bin/magneticflux
COPY configs/config.example.json /app/configs/config.json

RUN mkdir -p /app/data/cache /app/data/keys /app/data/output/local-http && \
    chown -R compass:compass /app

USER compass
EXPOSE 8080
VOLUME ["/app/data", "/app/configs"]

ENTRYPOINT ["/usr/local/bin/magneticflux"]
CMD ["-config", "/app/configs/config.json"]
