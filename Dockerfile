# Set ARTIFACT=prebuilt to copy a static Linux binary for the target architecture.
ARG ARTIFACT=compile
FROM --platform=$BUILDPLATFORM golang:1.27.4-bookworm AS compile
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY *.go ./
COPY web/index.html web/index.html
ARG TARGETOS
ARG TARGETARCH
RUN CGO_ENABLED=0 GOOS=$TARGETOS GOARCH=$TARGETARCH go build -trimpath -ldflags="-s -w" -o /relaypilot .

FROM scratch AS prebuilt
COPY dist/relaypilot /relaypilot

FROM ${ARTIFACT} AS artifact

# Create the state directory on the build platform, preserving its owner and
# permissions in the final image without running a target-architecture shell.
FROM --platform=$BUILDPLATFORM alpine:3.23 AS layout
RUN test -f /etc/ssl/certs/ca-certificates.crt && mkdir -p /rootfs/data && chown 10001:10001 /rootfs/data && chmod 700 /rootfs/data

FROM alpine:3.23
LABEL org.opencontainers.image.source="https://github.com/tim4431/relaypilot"
COPY --from=layout /rootfs/ /
COPY --from=artifact --chmod=755 /relaypilot /usr/local/bin/relaypilot
USER 10001:10001
HEALTHCHECK --interval=15s --timeout=5s --retries=4 CMD ["wget","-q","-O","/dev/null","http://127.0.0.1:18787/healthz"]
ENTRYPOINT ["/usr/local/bin/relaypilot","--init-data"]
CMD ["--container","--dir=/data"]
