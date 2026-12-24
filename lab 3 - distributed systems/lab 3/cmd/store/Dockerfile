FROM golang:1.24-alpine AS builder

WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download

COPY cmd ./cmd
COPY internal ./internal
RUN CGO_ENABLED=0 GOOS=linux go build -trimpath -ldflags="-s -w" -o /out/haystack-store ./cmd/store

FROM alpine:3.21
RUN apk add --no-cache ca-certificates tzdata
WORKDIR /app
COPY --from=builder /out/haystack-store /usr/local/bin/haystack-store
RUN mkdir -p /data/volumes

EXPOSE 9000
ENTRYPOINT ["/usr/local/bin/haystack-store"]
