.PHONY: build run test test-db vet fmt up down logs

build:
	go build ./...

run:
	go run ./cmd/server

test:
	go test ./...

test-db:
	# Rider integration tests use TEST_REDIS_URL on the published host port.
	docker compose up -d postgres redis
	TEST_DATABASE_URL="postgres://$${POSTGRES_USER:-tomato}:$${POSTGRES_PASSWORD:-tomato}@127.0.0.1:5433/$${POSTGRES_DB:-tomato}?sslmode=disable" TEST_REDIS_URL="redis://127.0.0.1:6380/0" go test ./...

vet:
	go vet ./...

fmt:
	gofmt -w $$(find . -type f -name '*.go' -not -path './vendor/*')

up:
	docker compose up --build

down:
	docker compose down

logs:
	docker compose logs -f
