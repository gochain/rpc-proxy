# Build rpc-proxy in a stock Go builder container
FROM golang:1.24-alpine AS builder

ENV D=/rpc-proxy
WORKDIR $D
# cache dependencies
COPY go.mod go.sum ./
RUN go mod download
# build static pure-Go binary
COPY . ./
RUN CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o /tmp/rpc-proxy .

# Pull binary into a minimal deploy alpine container
FROM alpine:latest
RUN apk --no-cache add ca-certificates
COPY --from=builder /tmp/rpc-proxy /usr/local/bin/
ENTRYPOINT ["rpc-proxy"]
