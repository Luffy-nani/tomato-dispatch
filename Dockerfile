FROM golang:1.25-alpine AS builder

WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY . .
RUN CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o /tomato-dispatch ./cmd/server

FROM gcr.io/distroless/static-debian12:nonroot
COPY --from=builder /tomato-dispatch /tomato-dispatch
EXPOSE 8080
USER nonroot:nonroot
ENTRYPOINT ["/tomato-dispatch", "--role=all"]
