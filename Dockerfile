FROM --platform=$BUILDPLATFORM golang:1.27.5-alpine@sha256:116c17d8c68fa18fe4d06e6701246279c4640780f2b45d91282fa33b3bc8e3b1 AS build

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

FROM gcr.io/distroless/static-debian12:nonroot@sha256:afa5c872c891853ca7fcf1f12c3edb23f7eeef36189728842dd51042ff57f7ab

COPY --from=build --chown=65532:65532 /out/distribution-front /distribution-front
LABEL org.opencontainers.image.source="https://github.com/bendikwa/distribution-front"
USER 65532:65532
EXPOSE 8080
ENTRYPOINT ["/distribution-front"]
