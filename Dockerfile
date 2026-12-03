# Stage 1: Build the Go binaries
FROM golang:1.26.4-alpine@sha256:3ad57304ad93bbec8548a0437ad9e06a455660655d9af011d58b993f6f615648 AS builder

WORKDIR /app

# Copy dependency manifests
COPY go.mod go.sum ./
RUN go mod download

# Copy runtime source only, not fixtures, credentials or local evidence.
COPY cmd ./cmd
COPY internal ./internal

# Compile static Go server binary and migrate binary (CGO disabled)
RUN CGO_ENABLED=0 GOOS=linux go build -ldflags="-s -w" -o /app/server ./cmd/server/main.go
RUN CGO_ENABLED=0 GOOS=linux go build -ldflags="-s -w" -o /app/migrate ./cmd/migrate/main.go

# Stage 2: Build the minimal runner image
FROM alpine:3.19@sha256:6baf43584bcb78f2e5847d1de515f23499913ac9f12bdf834811a3145eb11ca1

RUN apk --no-cache add ca-certificates tzdata

WORKDIR /app

# Copy compiled binaries from builder stage
COPY --from=builder /app/server /app/server
COPY --from=builder /app/migrate /app/migrate

# Copy migrations files
COPY migrations /app/migrations

# Document the port
EXPOSE 5000

# Set entrypoint to start the server
ENTRYPOINT ["/app/server"]
