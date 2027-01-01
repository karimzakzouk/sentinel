# syntax=docker/dockerfile:1
FROM golang:1.27-alpine AS builder
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY . .
RUN CGO_ENABLED=0 GOOS=linux go build -trimpath -ldflags="-s -w" -o /out/sentinel ./cmd/sentinel

FROM golang:1.24-alpine
# Language toolchains for the local fix-verification sandbox. The judge verifies fixes by running
# each repository's own discovered test command; without these runtimes every non-Go repository
# (and `go test -race`, which needs cgo) falls back to unverified Tier C drafts.
RUN apk add --no-cache git ca-certificates bash make gcc musl-dev g++ cmake samurai pkgconf protobuf-dev grpc-dev grpc-plugins \
      python3 py3-pip nodejs npm ruby ruby-dev ruby-bundler maven openjdk21-jdk cargo rust && \
      python3 -m venv /opt/pysandbox && /opt/pysandbox/bin/pip install --no-cache-dir pytest pytest-asyncio && \
      adduser -D -u 10001 sentinel && mkdir -p /data /tmp/gocache /tmp/gopath && chown -R sentinel:sentinel /data /tmp/gocache /tmp/gopath /opt/pysandbox
ENV GOCACHE=/tmp/gocache GOPATH=/tmp/gopath HOME=/data
# Python deps installed by discovered setup steps land in a writable venv that owns pytest.
ENV PATH=/opt/pysandbox/bin:$PATH
COPY --from=builder /out/sentinel /usr/local/bin/sentinel
USER 10001:10001
WORKDIR /data
EXPOSE 8080
ENTRYPOINT ["sentinel"]
CMD ["serve", "--config", "/etc/sentinel/sentinel.yaml"]
