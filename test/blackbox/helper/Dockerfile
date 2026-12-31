FROM golang:1.24-alpine AS build
WORKDIR /src
COPY main.go .
RUN CGO_ENABLED=0 go build -o /helper main.go

FROM alpine:3.20
RUN apk add --no-cache git
COPY --from=build /helper /usr/local/bin/helper
EXPOSE 8080
ENTRYPOINT ["/usr/local/bin/helper"]
