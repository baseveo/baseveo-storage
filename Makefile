.PHONY: build test test-integration lint check

build:
	go build -o bin/storage ./cmd/storage

test:
	go test -race ./...

# Needs BASEVEO_STORAGE_TEST_DATABASE_URL pointing at a disposable database, as a superuser:
# the tests create roles and drop the storage schema. Disk tests use temporary directories. Those
# of the remote store need the BASEVEO_STORAGE_TEST_S3_ variables, see README.md.
test-integration:
	go test -race -count=1 -p 1 -tags integration ./internal/postgres/... ./internal/disk/... ./internal/s3/... ./cmd/storage/...

lint:
	golangci-lint run ./...

check: lint test build
