.PHONY: build run test test-db vet fmt up down logs

build:
	go build ./...

run:
	go run ./cmd/server

test:
	go test ./...

test-db:
	docker compose up -d postgres
	TEST_DATABASE_URL="postgres://$${POSTGRES_USER:-tomato}:$${POSTGRES_PASSWORD:-tomato}@localhost:5432/$${POSTGRES_DB:-tomato}?sslmode=disable" go test ./...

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
