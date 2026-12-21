.PHONY: build run test vet fmt up down logs

build:
	go build ./...

run:
	go run ./cmd/server

test:
	go test ./...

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
