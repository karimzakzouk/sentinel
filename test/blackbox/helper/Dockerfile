FROM golang:1.24-alpine AS build
WORKDIR /src
COPY main.go .
RUN CGO_ENABLED=0 go build -o /helper main.go

FROM alpine:3.20
RUN apk add --no-cache git git-daemon && test -x /usr/libexec/git-core/git-http-backend
COPY --from=build /helper /usr/local/bin/helper
EXPOSE 8080
ENTRYPOINT ["/usr/local/bin/helper"]
