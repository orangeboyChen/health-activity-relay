FROM oven/bun:1.3.14-alpine AS admin
WORKDIR /src/_web
COPY _web/package.json _web/bun.lock ./
RUN bun install --frozen-lockfile
COPY _web/tsconfig.json ./
COPY _web/src ./src
RUN bun run build

FROM golang:1.25-alpine AS build
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY main.go ./
COPY internal ./internal
COPY --from=admin /src/internal/relay/admin/*.js ./internal/relay/admin/
ENV CGO_ENABLED=0
RUN go build -trimpath -ldflags="-s -w" -o /out/health-activity-relay . \
    && mkdir -p /out/data

FROM golang:1.26.2-bookworm AS oauth

ADD --checksum=sha256:c46592def36c08d090465d0a125ad1c1b8aa4e5006a6cb919b062d81d3d29a53 https://codeload.github.com/sigbit/mcp-auth-proxy/tar.gz/refs/tags/v2.11.3 /tmp/upstream.tar.gz
WORKDIR /src
RUN tar -xzf /tmp/upstream.tar.gz --strip-components=1
COPY deploy/mcp-oauth/oauth-compat.patch /tmp/oauth-compat.patch
RUN git apply --check --unidiff-zero /tmp/oauth-compat.patch && git apply --unidiff-zero /tmp/oauth-compat.patch
RUN --mount=type=cache,target=/go/pkg/mod --mount=type=cache,target=/root/.cache/go-build \
    go test ./pkg/idp && CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o /out/mcp-auth-proxy .

FROM scratch
LABEL org.opencontainers.image.source="https://github.com/orangeboyChen/health-activity-relay"
LABEL org.opencontainers.image.description="A self-hosted Health Auto Export receiver and activity feed"
COPY --from=build /etc/ssl/certs/ca-certificates.crt /etc/ssl/certs/ca-certificates.crt
COPY --from=build /out/health-activity-relay /health-activity-relay
COPY --from=oauth /out/mcp-auth-proxy /mcp-auth-proxy
COPY --from=oauth /src/LICENSE /usr/local/share/licenses/mcp-auth-proxy/LICENSE
COPY --from=build --chown=65532:65532 /out/data/ /data/
ENV DATA_DIR=/data
USER 65532:65532
EXPOSE 8080
ENTRYPOINT ["/health-activity-relay"]
