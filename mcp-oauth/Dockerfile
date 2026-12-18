FROM ghcr.io/astral-sh/uv:0.11.28 AS uv

FROM python:3.13-slim AS build
COPY --from=uv /uv /usr/local/bin/uv
WORKDIR /app
COPY pyproject.toml uv.lock ./
RUN uv sync --locked --no-dev --no-install-project

FROM python:3.13-slim
LABEL org.opencontainers.image.source="https://github.com/orangeboyChen/health-activity-relay"
WORKDIR /app
ENV FASTMCP_HOME=/data PYTHONDONTWRITEBYTECODE=1 PYTHONUNBUFFERED=1
RUN install -d -m 0700 -o 65532 -g 65532 /data
COPY --from=build /app/.venv /app/.venv
COPY proxy.py .
USER 65532:65532
EXPOSE 8081
ENTRYPOINT ["/app/.venv/bin/python", "/app/proxy.py"]
