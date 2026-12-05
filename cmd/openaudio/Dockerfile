# The Audius MCP server, as one JavaScript file built in AudiusProject/apps
# (packages/audius-mcp, "bundle" stage). Nodes run it only when
# OPENAUDIO_MCP_ENABLED=true.
ARG AUDIUS_MCP_IMAGE=audius/mcp-bundle:latest
FROM ${AUDIUS_MCP_IMAGE} AS audius-mcp

FROM debian:bookworm-slim AS prod

RUN apt-get update && \
    apt-get install -y --no-install-recommends \
    ca-certificates \
    ffmpeg \
    libfftw3-single3 \
    libfftw3-double3 \
    libsndfile1 \
    libaubio5 \
    libopus0 \
    libvorbis0a \
    libogg0 \
    libflac12 \
    curl \
    postgresql-15 && \
    rm -rf /var/lib/apt/lists/* && \
    update-ca-certificates

RUN mkdir -p /data/postgres && \
    chown -R postgres:postgres /data/postgres && \
    chmod -R 700 /data/postgres

RUN localedef -i en_US -f UTF-8 en_US.UTF-8

COPY --from=audius/cpp:bookworm /bin/analyze-key /bin/
COPY --from=audius/cpp:bookworm /bin/analyze-bpm /bin/
COPY --from=audius/cpp:bookworm /usr/local/lib/libkeyfinder.so* /usr/local/lib/
RUN ldconfig

# Runtime and bundle for the optional Audius MCP server (see pkg/mcp).
COPY --from=node:24.23.0-bookworm-slim /usr/local/bin/node /usr/local/bin/node
COPY --from=audius-mcp /audius-mcp.mjs /opt/audius-mcp/audius-mcp.mjs

RUN mkdir -p /env
COPY ./cmd/openaudio/env/* /env/

RUN mkdir -p /etc/openaudio
COPY ./cmd/openaudio/postgres-defaults.conf /etc/openaudio/postgres-defaults.conf

COPY ./cmd/openaudio/entrypoint.sh /bin/entrypoint.sh
RUN chmod +x /bin/entrypoint.sh

ARG GIT_SHA
ENV GIT_SHA=$GIT_SHA

EXPOSE 80
EXPOSE 443
EXPOSE 26656

VOLUME ["/data"]

ARG PREBUILT_BINARY
COPY ${PREBUILT_BINARY} /bin/openaudio
RUN chmod +x /bin/openaudio

ARG PREBUILT_ROLLBACK_BINARY
COPY ${PREBUILT_ROLLBACK_BINARY} /bin/rollback
RUN chmod +x /bin/rollback

COPY ./cmd/rollback/entrypoint.sh /bin/rollback-entrypoint.sh
RUN chmod +x /bin/rollback-entrypoint.sh

ENTRYPOINT ["/bin/entrypoint.sh"]


# Image on which to base anything used for development, testing, etc.
FROM prod AS toolbase 

COPY ./dev/tls/cert.pem /usr/share/ca-certificates/devnet.crt
RUN chmod 644 /usr/share/ca-certificates/devnet.crt && \
    echo "devnet.crt" >> /etc/ca-certificates.conf && \
    update-ca-certificates && \
    rm -rf /var/lib/apt/lists/* && \
    apt-get update && apt-get install -y curl


# Image from which go tests can be executed in the same network
# with all the openaudio deps installed
FROM toolbase AS harness

COPY --from=golang:alpine /usr/local/go/ /usr/local/go/

ENV GOPATH="/go"
ENV GOROOT="/usr/local/go"
ENV PATH="/usr/local/go/bin:${PATH}"

COPY ./cmd/openaudio/.initdb /app/openaudio/.initdb

WORKDIR /app
COPY go.mod go.sum ./
COPY pkg/etl/go.mod pkg/etl/go.sum pkg/etl/
RUN go mod download

ENV OPENAUDIO_TEST_HARNESS_MODE="true"


# Image for running openaudio during CI tests.
# Ideally nothing should be added here unless strictly necessary.
FROM toolbase AS ci
# no-op


# Image for running openaudio for development.
# Add any developer convenience tools or state here that don't belong in CI
FROM toolbase AS dev

# Install Go for development (needed for wgo hot reloading)
COPY --from=golang:alpine /usr/local/go/ /usr/local/go/
ENV GOPATH="/go"
ENV GOROOT="/usr/local/go"
ENV PATH="/usr/local/go/bin:/go/bin:${PATH}"
ENV GO111MODULE=on

# Install git (needed for go install to fetch from GitHub)
RUN apt-get update && apt-get install -y --no-install-recommends git && rm -rf /var/lib/apt/lists/*

# Pre-download Go module dependencies for faster hot reloading
# This avoids downloading all dependencies on first run
WORKDIR /app
COPY go.mod go.sum ./
COPY pkg/etl/go.mod pkg/etl/go.sum pkg/etl/
RUN go mod download

# Install wgo for hot reloading
RUN go install github.com/bokwoon95/wgo@latest
