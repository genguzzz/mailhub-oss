# syntax=docker/dockerfile:1
# Pure Go (modernc sqlite, no CGO): cross-compile on the build platform, ship a distroless static image.
FROM --platform=$BUILDPLATFORM golang:1.26-alpine AS build
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY *.go ./
COPY core/ ./core/
ARG TARGETOS TARGETARCH VERSION=dev
RUN CGO_ENABLED=0 GOOS=$TARGETOS GOARCH=$TARGETARCH \
    go build -trimpath -ldflags "-s -w -X main.version=${VERSION}" -o /out/mailhub . \
 && mkdir -p /out/data

FROM gcr.io/distroless/static-debian12:nonroot
LABEL org.opencontainers.image.source="https://github.com/genguzzz/mailhub-oss" \
      org.opencontainers.image.description="Self-hosted mailbox manager: NodeSeek Mail API + IMAP, SOCKS5 egress, OTP wait API"
COPY --from=build /out/mailhub /usr/local/bin/mailhub
COPY --from=build --chown=65532:65532 /out/data /data
# MAILHUB_TOKEN is required (the server refuses a non-loopback listen without it).
# MAILHUB_PROXY defaults to socks5://127.0.0.1:10820; point it at your SOCKS5 proxy, or set it to "direct".
ENV MAILHUB_LISTEN=0.0.0.0:8096 \
    MAILHUB_DATA=/data
VOLUME /data
EXPOSE 8096
USER 65532:65532
HEALTHCHECK --interval=30s --timeout=6s --start-period=10s --retries=3 CMD ["mailhub", "health"]
ENTRYPOINT ["mailhub"]
CMD ["serve"]
