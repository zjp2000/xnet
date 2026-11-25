# Adapted from Glue for XNet (see README.md).
FROM golang:1.27.4-bookworm AS build
WORKDIR /src

COPY go.mod go.sum ./
RUN go mod download

COPY build.sh ./
COPY cni-plugins/ cni-plugins/
COPY xnetd/ xnetd/
RUN CGO_ENABLED=0 bash build.sh -mod=readonly -trimpath -ldflags="-s -w"

FROM debian:bookworm-slim

RUN apt-get update \
    && apt-get install -y --no-install-recommends ca-certificates iptables \
    && rm -rf /var/lib/apt/lists/*

COPY --from=build /src/bin/xnet /src/bin/xnetd /bin/
COPY LICENSE /usr/share/doc/xnet/LICENSE
CMD ["/bin/xnetd"]
