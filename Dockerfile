FROM golang:1.25-alpine AS build
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY main.go ./
COPY internal/relay ./internal/relay
ENV CGO_ENABLED=0
RUN go build -trimpath -ldflags="-s -w" -o /out/health-activity-relay . \
    && mkdir -p /out/data

FROM scratch
LABEL org.opencontainers.image.source="https://github.com/orangeboyChen/health-activity-relay"
LABEL org.opencontainers.image.description="A self-hosted Health Auto Export receiver and activity feed"
COPY --from=build /etc/ssl/certs/ca-certificates.crt /etc/ssl/certs/ca-certificates.crt
COPY --from=build /out/health-activity-relay /health-activity-relay
COPY --from=build --chown=65532:65532 /out/data/ /data/
ENV DATA_DIR=/data
USER 65532:65532
EXPOSE 8080
ENTRYPOINT ["/health-activity-relay"]
