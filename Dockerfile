# --build-arg TINYASR=1 builds in the tinyasr recognizer (models.asr.engine:
# tinyasr), a Rust library.
ARG TINYASR=0

FROM node:24.15.0-bookworm-slim AS web-builder
WORKDIR /web
COPY web/package.json web/package-lock.json ./
RUN npm ci
COPY web/ ./
RUN npm run build

# tinyasr-0 is empty; only the stage TINYASR chooses is built.
FROM rust:1.95-bookworm AS tinyasr-1
COPY scripts/build_tinyasr.sh /src/scripts/
RUN /src/scripts/build_tinyasr.sh /third_party/tinyasr

FROM scratch AS tinyasr-0
WORKDIR /third_party/tinyasr

FROM tinyasr-${TINYASR} AS tinyasr

FROM golang:1.26.5-bookworm AS go-base
RUN apt-get update && apt-get install -y --no-install-recommends \
    alsa-utils libopus-dev libopusfile-dev libspeexdsp-dev pkg-config bzip2 \
    && rm -rf /var/lib/apt/lists/*
WORKDIR /app

FROM go-base AS builder
COPY go.mod go.sum ./
RUN go mod download
COPY cmd/ cmd/
COPY internal/ internal/
COPY scripts/ scripts/
COPY config.yaml ./
COPY --from=web-builder /web/dist internal/webserver/dist
COPY --from=tinyasr /third_party/tinyasr third_party/tinyasr
RUN if [ -f third_party/tinyasr/libtinyasr.a ]; then go env -w GOFLAGS=-tags=tinyasr; fi && \
    go build -trimpath -o /out/gocalis ./cmd
# The sherpa Go package links native libraries from its module cache. Copy just
# the libraries for this architecture so the runtime never needs the Go cache.
RUN mkdir -p /out/lib && \
    case "$(go env GOARCH)" in \
      amd64) native_arch=x86_64-unknown-linux-gnu ;; \
      arm64) native_arch=aarch64-unknown-linux-gnu ;; \
      arm) native_arch=arm-unknown-linux-gnueabihf ;; \
      *) exit 1 ;; \
    esac && \
    native_module_dir=$(go list -m -f '{{.Dir}}' github.com/k2-fsa/sherpa-onnx-go-linux) && \
    cp "$native_module_dir/lib/$native_arch/"*.so /out/lib/

FROM builder AS test
CMD ["go", "test", "-race", "-timeout=2m", "./..."]

FROM debian:bookworm-slim AS runtime
RUN apt-get update && apt-get install -y --no-install-recommends \
    alsa-utils ca-certificates libopus0 libopusfile0 libspeexdsp1 libgomp1 \
    && rm -rf /var/lib/apt/lists/*
WORKDIR /app
COPY --from=builder /out/gocalis /usr/local/bin/gocalis
COPY --from=builder /out/lib/ /opt/gocalis/lib/
COPY config.yaml /app/config.yaml
COPY keywords.txt /app/keywords.txt
ENV LD_LIBRARY_PATH=/opt/gocalis/lib
EXPOSE 8080 9090
ENTRYPOINT ["gocalis"]
