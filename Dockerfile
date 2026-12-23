FROM golang:1.26 AS build
WORKDIR /src

RUN apt-get update && apt-get install -y --no-install-recommends make \
    && rm -rf /var/lib/apt/lists/*
COPY go.mod go.sum ./
RUN go mod download

COPY Makefile ./
COPY cmd/ cmd/
COPY internal/ internal/
RUN CGO_ENABLED=0 make build GO_BUILD_FLAGS='-mod=readonly -trimpath -ldflags="-s -w"'

FROM --platform=$BUILDPLATFORM alpine:3.23 AS cni-plugins
ARG TARGETARCH
RUN apk add --no-cache ca-certificates curl
RUN set -eux; \
    version=v1.8.0; \
    case "${TARGETARCH}" in \
        amd64) checksum=ab3bda535f9d90766cccc90d3dddb5482003dd744d7f22bcf98186bf8eea8be6 ;; \
        arm64) checksum=57ce466fc3b79db1f19b8f4c63e07a1112306efa53c94fe810a2150dd9e07ddb ;; \
        *) echo "Unsupported CNI plugin architecture: ${TARGETARCH}" >&2; exit 1 ;; \
    esac; \
    archive="cni-plugins-linux-${TARGETARCH}-${version}.tgz"; \
    curl -fsSL --retry 3 --max-time 120 -o "/tmp/${archive}" \
        "https://github.com/containernetworking/plugins/releases/download/${version}/${archive}"; \
    echo "${checksum}  /tmp/${archive}" | sha256sum -c -; \
    mkdir -p /plugins /licenses; \
    tar -xzf "/tmp/${archive}" -C /plugins ./ipvlan ./host-local; \
    chmod 0755 /plugins/ipvlan /plugins/host-local; \
    tar -xOzf "/tmp/${archive}" ./LICENSE > /licenses/LICENSE; \
    printf '%s\n' "ipvlan and host-local from CNI plugins ${version} (https://github.com/containernetworking/plugins)" \
        'Copyright 2015 CNI authors. Licensed under the Apache License, Version 2.0.' > /licenses/NOTICE

FROM alpine:3.23
RUN apk add --no-cache ca-certificates iptables nftables
COPY --from=build /src/bin/xnet /src/bin/xnetd /bin/
COPY --from=cni-plugins /plugins/ /opt/xnet/cni/
COPY --from=cni-plugins /licenses/ /usr/share/licenses/cni-plugins/
CMD ["/bin/xnetd"]
