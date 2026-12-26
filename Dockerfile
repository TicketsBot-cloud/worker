# Build container
FROM golang:1.26-trixie AS builder

RUN go version

RUN apt-get update && \
    apt-get install -y --no-install-recommends "zlib1g-dev=1:1.3.*" && \
    rm -rf /var/lib/apt/lists/*

COPY . /go/src/github.com/TicketsBot-cloud/worker
WORKDIR /go/src/github.com/TicketsBot-cloud/worker

RUN git submodule update --init --recursive --remote

RUN set -eux && \
    go mod download && \
    go mod verify

RUN GOOS=linux GOARCH=amd64 \
    go build \
    -tags=jsoniter \
    -trimpath \
    -o main cmd/worker/main.go

# Prod container
FROM debian:trixie-slim

RUN apt-get update && \
    apt-get upgrade -y && \
    rm -rf /var/lib/apt/lists/* && \
    useradd -m -u 1000 container

COPY --from=builder /etc/ssl/certs/ca-certificates.crt /etc/ssl/certs/ca-certificates.crt
COPY --from=builder /go/src/github.com/TicketsBot-cloud/worker/main /srv/worker/main
COPY --from=builder /go/src/github.com/TicketsBot-cloud/worker/locale /srv/worker/locale

USER 1000
WORKDIR /srv/worker

CMD ["/srv/worker/main"]
