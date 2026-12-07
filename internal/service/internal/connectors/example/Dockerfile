# Build from the repo root, with the manifest as the label's value:
#   docker build -f internal/service/internal/connectors/example/Dockerfile \
#     --build-arg MANIFEST="$(cat internal/service/internal/connectors/example/manifest.yml)" .
FROM golang:1.27.4-alpine AS builder

WORKDIR /app
COPY go.mod go.sum* ./
RUN go mod download
COPY . .
RUN CGO_ENABLED=0 go build -o /connector-example ./internal/service/internal/connectors/example/cmd

FROM alpine:3.24
ARG MANIFEST
LABEL dev.stackr.connector.manifest=$MANIFEST
RUN apk --no-cache add ca-certificates && adduser -D -H -u 10001 connector
COPY --from=builder /connector-example /connector-example
USER connector
EXPOSE 8080
ENTRYPOINT ["/connector-example"]
