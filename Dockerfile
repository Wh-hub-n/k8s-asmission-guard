FROM golang:1.22-alpine AS builder
WORKDIR /src
COPY go.mod ./
COPY cmd/ ./cmd/
COPY internal/ ./internal/
RUN CGO_ENABLED=0 GOOS=linux go build -trimpath -ldflags="-s -w" -o /out/guard ./cmd/server

FROM alpine:3.20
RUN apk add --no-cache ca-certificates && addgroup -S -g 65532 guard && adduser -S -u 65532 -G guard guard
COPY --from=builder /out/guard /usr/local/bin/guard
USER 65532:65532
EXPOSE 8443 9090
ENTRYPOINT ["/usr/local/bin/guard"]
