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

FROM alpine:3.23
RUN apk add --no-cache ca-certificates iptables nftables
COPY --from=build /src/bin/xnet /src/bin/xnetd /bin/
CMD ["/bin/xnetd"]
