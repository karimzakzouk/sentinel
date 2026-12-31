# syntax=docker/dockerfile:1
FROM golang:1.27-alpine AS builder
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY . .
RUN CGO_ENABLED=0 GOOS=linux go build -trimpath -ldflags="-s -w" -o /out/sentinel ./cmd/sentinel

FROM alpine:3.21
RUN adduser -D -u 10001 sentinel && mkdir -p /data && chown sentinel:sentinel /data
COPY --from=builder /out/sentinel /usr/local/bin/sentinel
USER 10001:10001
WORKDIR /data
EXPOSE 8080
ENTRYPOINT ["sentinel"]
CMD ["serve", "--config", "/etc/sentinel/sentinel.yaml"]
