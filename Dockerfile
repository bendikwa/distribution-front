FROM golang:1.27.4-alpine AS build

WORKDIR /src
COPY . .
RUN mkdir -p /out && \
    CGO_ENABLED=0 GOOS=linux go build \
      -trimpath \
      -buildvcs=false \
      -ldflags="-s -w" \
      -o /out/distribution-front .

FROM gcr.io/distroless/static-debian12:nonroot

COPY --from=build --chown=65532:65532 /out/distribution-front /distribution-front
USER 65532:65532
EXPOSE 8080
ENTRYPOINT ["/distribution-front"]
