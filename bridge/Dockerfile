FROM golang:1.22-alpine AS builder
WORKDIR /app
COPY go.mod go.sum ./
RUN go mod download
COPY . .
RUN go build -o bridge ./bridge

FROM alpine:3.19
WORKDIR /app
COPY --from=builder /app/bridge .

# Required: shared secret must match GOCHAT_PEER_SECRET on every chat server
ENV GOCHAT_PEER_SECRET=""
# Required: comma-separated WebSocket URLs of servers to bridge
ENV GOCHAT_PEERS=""

CMD ["./bridge"]
