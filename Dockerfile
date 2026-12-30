# Use --build-arg ARTIFACT=prebuilt with a static Linux binary in dist/
# when cross-building on the host, e.g. on emulated Docker engines.
ARG ARTIFACT=compile
FROM golang:1.27.4-bookworm AS compile
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY *.go ./
COPY web/index.html web/index.html
RUN CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o /relaypilot .

FROM scratch AS prebuilt
COPY dist/relaypilot /relaypilot

FROM ${ARTIFACT} AS artifact
FROM alpine:3.23
RUN test -f /etc/ssl/certs/ca-certificates.crt && mkdir /data && chown 10001:10001 /data && chmod 700 /data
COPY --from=artifact /relaypilot /usr/local/bin/relaypilot
USER 10001:10001
ENTRYPOINT ["/usr/local/bin/relaypilot"]
CMD ["--container","--dir=/data"]
