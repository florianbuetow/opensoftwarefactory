FROM python:3.13-alpine

# ok: dockerfile.no-env-defaults
ENV UV_COMPILE_BYTECODE=1 UV_LINK_MODE=copy UV_PYTHON_DOWNLOADS=never UV_PROJECT_ENVIRONMENT=/app/.venv

# ok: dockerfile.no-env-defaults
ENV PATH=/app/.venv/bin:$PATH PYTHONUNBUFFERED=1

# ok: dockerfile.no-env-defaults
ENV HOME=/tmp PYTHONUNBUFFERED=1

# ruleid: dockerfile.no-env-defaults
ENV HOME=/tmp PYTHONUNBUFFERED=1 PORT=8080 GIT_HOST_DATA=/data SEED_DIR=/seed

# ruleid: dockerfile.no-env-defaults
ENV PATH=/app/.venv/bin:$PATH PYTHONUNBUFFERED=1 TOOLS_DIR=/tools PORT=8080

# ruleid: dockerfile.no-env-defaults
ENV PYTHONUNBUFFERED=1 PYTHONDONTWRITEBYTECODE=1 HOME=/home/dev \
    DEVPOD_WORKSPACE=/workspace DEVPOD_CREDENTIAL_FILE=/credential/token \
    GITHELPER_STATE_DIR=/var/lib/githelper GITHELPER_HOME=/tmp/githelper-home

# ruleid: dockerfile.no-env-defaults
ENV PORT 8080
