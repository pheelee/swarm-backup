FROM --platform=$BUILDPLATFORM golang:1.27.5-alpine@sha256:8a75a689dd0c842764e6df05ff6d8a06fd2c2824f3668352f747bef28e6b39fa AS build

ARG TARGETOS
ARG TARGETARCH
ARG RESTIC_VERSION=0.20.0
ARG RESTIC_SHA256_AMD64=0ccd9fa7885074a24603b051e01bf9bd8b5e45d6a1791e9d9887e9e9372107f7
ARG RESTIC_SHA256_ARM64=1188daded239bccb5952a01d2ad33e77a0d3dc34f9d9fc1e7fdda618d44938ef

WORKDIR /src

RUN apk add --no-cache bzip2 ca-certificates curl tzdata

COPY go.mod go.sum ./
RUN go mod download
COPY . .

RUN mkdir -p /out && \
    CGO_ENABLED=0 GOOS="${TARGETOS}" GOARCH="${TARGETARCH}" \
      go build -trimpath -ldflags="-s -w" -o /out/sb ./cmd/sb && \
    CGO_ENABLED=0 GOOS="${TARGETOS}" GOARCH="${TARGETARCH}" \
      go build -trimpath -ldflags="-s -w" -o /out/sb-manager ./cmd/sb-manager

RUN mkdir -p /out/certs /out/zoneinfo && \
    cp /etc/ssl/certs/ca-certificates.crt /out/certs/ca-certificates.crt && \
    cp -a /usr/share/zoneinfo/. /out/zoneinfo/

FROM build AS restic-download

RUN set -eu; \
    case "${TARGETARCH}" in \
      amd64) checksum="${RESTIC_SHA256_AMD64}" ;; \
      arm64) checksum="${RESTIC_SHA256_ARM64}" ;; \
      *) echo "unsupported target architecture: ${TARGETARCH}" >&2; exit 1 ;; \
    esac; \
    archive="/tmp/restic_${RESTIC_VERSION}_linux_${TARGETARCH}.bz2"; \
    curl --fail --location --silent --show-error --retry 3 \
      "https://github.com/restic/restic/releases/download/v${RESTIC_VERSION}/restic_${RESTIC_VERSION}_linux_${TARGETARCH}.bz2" \
      --output "${archive}"; \
    printf '%s  %s\n' "${checksum}" "${archive}" | sha256sum -c -; \
    bunzip2 --stdout "${archive}" > /out/restic; \
    chmod 0755 /out/restic

FROM scratch AS swarm-backup
COPY --from=build /out/sb /usr/local/bin/sb
COPY --from=restic-download /out/restic /usr/local/bin/restic
COPY --from=build /out/certs/ca-certificates.crt /etc/ssl/certs/ca-certificates.crt
COPY --from=build /out/zoneinfo /usr/share/zoneinfo
ENV PATH=/usr/local/bin
ENTRYPOINT ["/usr/local/bin/sb"]

FROM scratch AS swarm-backup-manager
COPY --from=build /out/sb-manager /usr/local/bin/sb-manager
COPY --from=build /out/certs/ca-certificates.crt /etc/ssl/certs/ca-certificates.crt
COPY --from=build /out/zoneinfo /usr/share/zoneinfo
ENTRYPOINT ["/usr/local/bin/sb-manager"]

FROM build AS integration-build
RUN CGO_ENABLED=0 GOOS="${TARGETOS}" GOARCH="${TARGETARCH}" \
    go build -tags=integration -trimpath -ldflags="-s -w" \
      -o /out/sb-integration ./cmd/sb && \
    CGO_ENABLED=0 GOOS="${TARGETOS}" GOARCH="${TARGETARCH}" \
    go build -tags=integration -trimpath -ldflags="-s -w" \
      -o /out/sb-manager-integration ./cmd/sb-manager && \
    CGO_ENABLED=0 GOOS="${TARGETOS}" GOARCH="${TARGETARCH}" \
    go build -tags=integration -trimpath -ldflags="-s -w" \
      -o /out/sb-fixture ./internal/integrationtest/fixturecmd

FROM scratch AS swarm-backup-integration
COPY --from=integration-build /out/sb-integration /usr/local/bin/sb
COPY --from=integration-build /out/sb-manager-integration /usr/local/bin/sb-manager
COPY --from=integration-build /out/sb-fixture /usr/local/bin/sb-fixture
COPY --from=restic-download /out/restic /usr/local/bin/restic
COPY --from=build /out/certs/ca-certificates.crt /etc/ssl/certs/ca-certificates.crt
COPY --from=build /out/zoneinfo /usr/share/zoneinfo
ENV PATH=/usr/local/bin
ENTRYPOINT ["/usr/local/bin/sb"]
