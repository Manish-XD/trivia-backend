# syntax=docker/dockerfile:1
#
# Multi-stage build for the trivia backend.
#   Stage 1 (build): compile a static Go binary using the exact Go version.
#   Stage 2 (run):   copy just the binary into a tiny image.
#
# The question banks are embedded into the binary via go:embed at build time,
# so the final image needs no data files — just the one binary.

# ---- build stage ------------------------------------------------------------
FROM golang:1.25-alpine AS build

WORKDIR /src

# Download dependencies first (cached unless go.mod/go.sum change).
COPY go.mod go.sum ./
RUN go mod download

# Copy the rest of the source and build a static binary (CGO off so it runs on
# a minimal base image with no C libraries).
COPY . .
RUN CGO_ENABLED=0 GOOS=linux go build -o /app .

# ---- run stage --------------------------------------------------------------
FROM alpine:3.20

# Run as a non-root user for safety.
RUN adduser -D -u 10001 appuser
USER appuser

COPY --from=build /app /app

# Render (and most hosts) inject the PORT env var; our server reads it. EXPOSE is
# documentation only.
EXPOSE 8080

ENTRYPOINT ["/app"]
