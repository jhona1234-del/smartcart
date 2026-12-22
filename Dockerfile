FROM golang:alpine AS builder
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY *.go ./
COPY web ./web
RUN CGO_ENABLED=0 go build -ldflags="-s -w" -o smartcart .

FROM alpine:3.20
RUN apk add --no-cache ca-certificates tzdata wget && \
    ARCH=$(uname -m) && \
    if [ "$ARCH" = "x86_64" ]; then CF_ARCH="amd64"; \
    elif [ "$ARCH" = "aarch64" ]; then CF_ARCH="arm64"; \
    elif [ "$ARCH" = "armv7l" ]; then CF_ARCH="arm"; \
    else CF_ARCH="amd64"; fi && \
    wget -qO /usr/bin/cloudflared https://github.com/cloudflare/cloudflared/releases/latest/download/cloudflared-linux-${CF_ARCH} && \
    chmod +x /usr/bin/cloudflared
COPY --from=builder /src/smartcart /usr/bin/smartcart
COPY run.sh /
RUN chmod a+x /run.sh
CMD [ "/run.sh" ]
