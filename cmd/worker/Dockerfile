# Build from the project root: docker build -f cmd/worker/Dockerfile .
FROM golang:1.27.5-alpine AS build
WORKDIR /src

# Modules change less often than code, so they get their own cached layer.
COPY go.mod go.sum ./
RUN go mod download

COPY . .
RUN CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o /app ./cmd/worker

# Only the program: no shell or package manager, and not running as root.
FROM gcr.io/distroless/static-debian12:nonroot
COPY --from=build /app /app
ENTRYPOINT ["/app"]
