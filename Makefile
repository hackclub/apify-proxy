.PHONY: test lint build migrate run

test:
	scripts/with-postgres.sh go test -race -count=1 ./...

lint:
	@test -z "$$(gofmt -l .)" || { gofmt -l .; echo "run gofmt -w ."; exit 1; }
	go vet ./...
	golangci-lint run
	nilaway ./...

build:
	CGO_ENABLED=0 go build -trimpath -o bin/ ./cmd/...

migrate:
	go run ./cmd/migrate

run:
	go run ./cmd/server
