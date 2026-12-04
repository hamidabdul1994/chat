FROM golang:1.22-alpine AS builder
WORKDIR /app
COPY go.mod go.sum ./
RUN go mod download
COPY *.go ./
RUN go build -o chat .

FROM alpine:3.19
WORKDIR /app
COPY --from=builder /app/chat .
COPY static ./static
EXPOSE 8080
CMD ["./chat"]
