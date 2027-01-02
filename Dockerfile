# syntax=docker/dockerfile:1

FROM --platform=$BUILDPLATFORM golang:1.26-alpine AS builder
ARG TARGETOS=linux
ARG TARGETARCH
ARG TARGETVARIANT
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY . .
RUN if [ "${TARGETARCH}" = "arm" ] && [ -n "${TARGETVARIANT}" ]; then export GOARM="${TARGETVARIANT#v}"; fi && \
    CGO_ENABLED=0 GOOS="${TARGETOS}" GOARCH="${TARGETARCH}" go build -trimpath -ldflags="-s -w" -o /out/xiaozhi-go ./cmd/xiaozhi-go && \
    mkdir -p /out/data

FROM gcr.io/distroless/static-debian12:nonroot
WORKDIR /app
COPY --from=builder /out/xiaozhi-go /app/xiaozhi-go
COPY --from=builder --chown=65532:65532 /out/data /app/data
COPY configs/config.example.yaml /app/configs/config.yaml
EXPOSE 8003 8000 1883
EXPOSE 8884/udp
VOLUME ["/app/data"]
HEALTHCHECK --interval=30s --timeout=5s --start-period=5s --retries=3 CMD ["/app/xiaozhi-go", "-config", "/app/configs/config.yaml", "-healthcheck"]
ENTRYPOINT ["/app/xiaozhi-go"]
CMD ["-config", "/app/configs/config.yaml"]
