FROM golang:1.26.2-bookworm AS build

ADD --checksum=sha256:c46592def36c08d090465d0a125ad1c1b8aa4e5006a6cb919b062d81d3d29a53 https://codeload.github.com/sigbit/mcp-auth-proxy/tar.gz/refs/tags/v2.11.3 /tmp/upstream.tar.gz
WORKDIR /src
RUN tar -xzf /tmp/upstream.tar.gz --strip-components=1
COPY oauth-compat.patch /tmp/oauth-compat.patch
RUN git apply --check --unidiff-zero /tmp/oauth-compat.patch && git apply --unidiff-zero /tmp/oauth-compat.patch
RUN --mount=type=cache,target=/go/pkg/mod --mount=type=cache,target=/root/.cache/go-build \
    go test ./pkg/idp && CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o /out/mcp-auth-proxy .

FROM ghcr.io/sigbit/mcp-auth-proxy:v2.11.3@sha256:610c136ad70cfb7f55b1096b5354daa482d228e579f4edd088b856ef7ddf96ab
LABEL org.opencontainers.image.source="https://github.com/orangeboyChen/health-activity-relay"
COPY --from=build /out/mcp-auth-proxy /usr/local/bin/mcp-auth-proxy
COPY --from=build /src/LICENSE /usr/local/share/licenses/mcp-auth-proxy/LICENSE
