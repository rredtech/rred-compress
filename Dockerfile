# AVIF=true adds libheif with the AOM AV1 encoder (~+25 MB); the default image is WebP-only.
ARG GO_VERSION=1.27
ARG ALPINE_VERSION=3.24

FROM golang:${GO_VERSION}-alpine${ALPINE_VERSION} AS build
RUN apk add --no-cache build-base pkgconf vips-dev
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY . .
RUN --mount=type=cache,target=/root/.cache/go-build \
    CGO_ENABLED=1 go build -trimpath -ldflags="-s -w" -o /out/rred-compress ./cmd/rred-compress

# Test stage: `docker build --target test .` runs the Go tests against the same libvips.
FROM build AS test
RUN apk add --no-cache vips-heif libheif-aom
RUN --mount=type=cache,target=/root/.cache/go-build CGO_ENABLED=1 go test ./...

FROM alpine:${ALPINE_VERSION}
ARG AVIF=false
RUN apk add --no-cache vips ca-certificates \
 && if [ "$AVIF" = "true" ]; then apk add --no-cache vips-heif libheif-aom; fi \
 && addgroup -g 1000 rred && adduser -D -H -u 1000 -G rred rred
COPY --from=build /out/rred-compress /usr/local/bin/rred-compress
USER 1000:1000
ENV COMPRESS_DATA_DIR=/data
EXPOSE 18767
ENTRYPOINT ["rred-compress"]
CMD ["run"]
