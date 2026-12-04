FROM golang:1.27-alpine AS builder
WORKDIR /app
COPY go.mod go.sum ./
RUN go mod download
COPY *.go ./
COPY migrations ./migrations
RUN CGO_ENABLED=0 go build -o chat .

FROM alpine:3.21
WORKDIR /app
COPY --from=builder /app/chat .
COPY static ./static
# SQLite database (users, entry log, groups, compressed DMs) — mount a volume here.
VOLUME /app/data
EXPOSE 8080
CMD ["./chat"]
