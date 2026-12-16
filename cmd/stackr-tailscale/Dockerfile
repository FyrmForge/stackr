# Build with the module directory as context:
#   docker build -f cmd/stackr-tailscale/Dockerfile \
#     --build-arg MANIFEST="$(cat cmd/stackr-tailscale/manifest.yml)" cmd/stackr-tailscale
FROM golang:1.27.4-alpine AS builder

WORKDIR /app
COPY go.mod go.sum ./
RUN go mod download
COPY . .
RUN CGO_ENABLED=0 go build -trimpath -o /stackr-tailscale .

FROM alpine:3.24
ARG MANIFEST
LABEL dev.stackr.connector.manifest=$MANIFEST
ENV TS_NO_LOGS_NO_SUPPORT=true
RUN apk --no-cache add ca-certificates && adduser -D -H -u 10001 connector
COPY --from=builder /stackr-tailscale /stackr-tailscale
USER connector
EXPOSE 8080
ENTRYPOINT ["/stackr-tailscale"]
