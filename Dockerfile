# Built on the runner's own platform and cross-compiled by Go: much faster than emulating
# arm64 with QEMU.
FROM --platform=$BUILDPLATFORM golang:1.27 AS build
ARG TARGETOS TARGETARCH
# The release workflow passes the tag; a local build reports "dev".
ARG VERSION=dev
WORKDIR /source
# The modules of go.mod, checked against go.sum: downloaded again only when one of them changes.
COPY go.mod go.sum ./
RUN go mod download
COPY . .
# vendor/ only exists in this stage: it holds what the binary is built from, licenses included.
RUN go mod vendor
RUN CGO_ENABLED=0 GOOS=$TARGETOS GOARCH=$TARGETARCH go build -trimpath -ldflags="-s -w -X main.version=${VERSION}" -o /out/storage ./cmd/storage
# The image has no shell to create the data directory: build it here, owned by nonroot, so a
# volume mounted on it starts writable.
RUN mkdir -p /out/data
# The binary contains these modules and Go's standard library, whose licenses require
# their text to come with it.
RUN mkdir -p /out/licenses/go && cp LICENSE /out/licenses/ && cp /usr/local/go/LICENSE /out/licenses/go/ && \
    find vendor -type f \( -iname 'LICENSE*' -o -iname 'COPYING*' -o -iname 'NOTICE*' -o -iname 'PATENTS*' \) \
        ! -name '*.go' -exec cp --parents {} /out/licenses/ \;

FROM gcr.io/distroless/static-debian13:nonroot
COPY --from=build /out/storage /storage
COPY --from=build /out/licenses /licenses
COPY --from=build --chown=65532:65532 /out/data /data
EXPOSE 8004
ENTRYPOINT ["/storage"]
