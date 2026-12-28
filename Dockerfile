# syntax=docker/dockerfile:1

FROM golang:1.27-alpine AS build
WORKDIR /src
COPY go.mod ./
COPY cmd ./cmd
COPY internal ./internal
COPY web ./web
ARG VERSION=dev
RUN CGO_ENABLED=0 go build -trimpath -ldflags="-s -w -X main.version=${VERSION}" -o /out/gogetit ./cmd/gogetit
# World-writable so the container works under any --user, with named volumes too.
RUN mkdir -p /out/root/data /out/root/downloads && chmod 0777 /out/root/data /out/root/downloads

FROM gcr.io/distroless/static-debian12:nonroot
COPY --from=build /out/gogetit /usr/local/bin/gogetit
# Copied as entries of a parent directory so their mode survives the COPY.
COPY --from=build /out/root/ /
ENV GOGETIT_LISTEN=:8080 \
    GOGETIT_DATA_DIR=/data \
    GOGETIT_DOWNLOAD_DIR=/downloads
VOLUME ["/data", "/downloads"]
EXPOSE 8080
HEALTHCHECK --interval=30s --timeout=5s --start-period=5s --retries=3 \
    CMD ["/usr/local/bin/gogetit", "healthcheck"]
ENTRYPOINT ["/usr/local/bin/gogetit"]
