# The base images are pinned by the digest of their index, for both architectures: Dependabot updates
# them.
# Built on the runner's own platform and cross-compiled by Go: much faster than emulating
# arm64 with QEMU.
FROM --platform=$BUILDPLATFORM golang:1.27@sha256:3e9fdd830830e9c6005d172aefd8a14aa1fd193c9975c6cb244b7810173f6d1a AS build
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

FROM gcr.io/distroless/static-debian13:nonroot@sha256:8ce6dd87e9823c5b48dcfb2c8604714ccb351ce59607327bcc4957448da279b5
COPY --from=build /out/storage /storage
COPY --from=build /out/licenses /licenses
COPY --from=build --chown=65532:65532 /out/data /data
EXPOSE 8004
ENTRYPOINT ["/storage"]
