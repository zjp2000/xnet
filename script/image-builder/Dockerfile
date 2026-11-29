# Modified for XNet.
FROM golang:1.27.4-bookworm AS build
WORKDIR /src

COPY go.mod go.sum ./
RUN go mod download

COPY build.sh ./
COPY cmd/ cmd/
COPY internal/ internal/
RUN CGO_ENABLED=0 bash build.sh -mod=readonly -trimpath -ldflags="-s -w"

FROM alpine:3.23

RUN apk add --no-cache ca-certificates iptables nftables

COPY --from=build /src/bin/xnet /src/bin/xnetd /bin/
CMD ["/bin/xnetd"]
