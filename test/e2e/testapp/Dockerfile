FROM golang:1.27-alpine AS builder
WORKDIR /src
COPY main.go .
RUN CGO_ENABLED=0 GOOS=linux go build -trimpath -ldflags="-s -w" -o /out/testapp main.go

FROM alpine:3.21
COPY --from=builder /out/testapp /usr/local/bin/testapp
EXPOSE 8081
ENTRYPOINT ["/usr/local/bin/testapp"]
