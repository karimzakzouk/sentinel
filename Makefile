.PHONY: proto build test lint fuzz clean

PROTO_FILES := proto/sentinel/plugin/v1/plugin.proto

proto:
	protoc -I proto 		--go_out=. --go_opt=module=github.com/karimzakzouk/sentinel 		--go-grpc_out=. --go-grpc_opt=module=github.com/karimzakzouk/sentinel 		$(PROTO_FILES)

build:
	CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o bin/sentinel ./cmd/sentinel

test:
	go vet ./...
	go test -race -count=1 -cover ./...

lint:
	golangci-lint run ./...

fuzz:
	go test -fuzz=FuzzRedactText -fuzztime=5s ./internal/redact
	go test -fuzz=FuzzDrainAdd -fuzztime=5s ./internal/logs
	go test -fuzz=FuzzCELEvaluate -fuzztime=5s ./internal/policy

clean:
	rm -rf bin/
