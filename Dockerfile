FROM --platform=$BUILDPLATFORM golang:1.27.4-alpine AS build

WORKDIR /src
COPY . .
ARG TARGETOS
ARG TARGETARCH
RUN mkdir -p /out && \
    CGO_ENABLED=0 GOOS=$TARGETOS GOARCH=$TARGETARCH go build \
      -trimpath \
      -buildvcs=false \
      -ldflags="-s -w" \
      -o /out/distribution-front .

FROM gcr.io/distroless/static-debian12:nonroot

COPY --from=build --chown=65532:65532 /out/distribution-front /distribution-front
LABEL org.opencontainers.image.source="https://github.com/bendikwa/distribution-front"
USER 65532:65532
EXPOSE 8080
ENTRYPOINT ["/distribution-front"]
