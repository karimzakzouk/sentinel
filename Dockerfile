# syntax=docker/dockerfile:1
FROM golang:1.27-alpine AS builder
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY . .
RUN CGO_ENABLED=0 GOOS=linux go build -trimpath -ldflags="-s -w" -o /out/sentinel ./cmd/sentinel

FROM golang:1.24-alpine
RUN apk add --no-cache git ca-certificates && adduser -D -u 10001 sentinel && mkdir -p /data /tmp/gocache /tmp/gopath && chown -R sentinel:sentinel /data /tmp/gocache /tmp/gopath
ENV GOCACHE=/tmp/gocache GOPATH=/tmp/gopath HOME=/data
COPY --from=builder /out/sentinel /usr/local/bin/sentinel
USER 10001:10001
WORKDIR /data
EXPOSE 8080
ENTRYPOINT ["sentinel"]
CMD ["serve", "--config", "/etc/sentinel/sentinel.yaml"]
