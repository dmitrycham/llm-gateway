# syntax=docker/dockerfile:1
FROM python:3.14.10-slim AS build
COPY --from=ghcr.io/astral-sh/uv:0.13.8 /uv /bin/uv
# System Python in both stages, so the venv's interpreter links stay valid after the copy.
ENV UV_COMPILE_BYTECODE=1 UV_LINK_MODE=copy UV_PYTHON_DOWNLOADS=0
WORKDIR /app
# Dependencies first: this layer is rebuilt only when the lock file changes.
RUN --mount=type=cache,target=/root/.cache/uv \
    --mount=type=bind,source=uv.lock,target=uv.lock \
    --mount=type=bind,source=pyproject.toml,target=pyproject.toml \
    uv sync --locked --no-dev --no-install-project --no-editable
COPY . .
RUN --mount=type=cache,target=/root/.cache/uv \
    uv sync --locked --no-dev --no-editable

FROM python:3.14.10-slim AS runtime
# The base tag lags behind Debian security fixes, and the release Trivy gate fails on
# fixable HIGH/CRITICAL findings: upgrade the installed packages from the trixie repos.
# release builds this stage with no-cache-filters, so a cached layer cannot hide new fixes.
# System pip is removed too: its vendored urllib3/msgpack/setuptools have fixable HIGH CVEs
# (LGW-27), and the runtime only runs Python programs from /app/.venv.
RUN apt-get update \
 && DEBIAN_FRONTEND=noninteractive apt-get upgrade -y \
 && rm -rf /var/lib/apt/lists/* \
 && python -m pip uninstall -y pip \
 && useradd --system --uid 10001 --no-create-home app
# The mount point of the documents volume (compose.yaml). A new named volume takes the owner
# of this directory; without it, the volume belongs to root and ai-service cannot write there.
RUN install -d -o 10001 -g 10001 /data/documents
# Only the venv: --no-editable installed the package into it, the source is not needed.
COPY --from=build /app/.venv /app/.venv
ENV PATH=/app/.venv/bin:$PATH PYTHONUNBUFFERED=1
USER 10001
EXPOSE 8000
# The indexing worker runs from the same image: python -m ai_service.worker
# (compose.yaml, deploy/k8s/llm-gateway/templates/ai-worker.yaml).
CMD ["uvicorn", "ai_service.api.app:create_app", "--factory", "--host", "0.0.0.0", "--port", "8000"]
