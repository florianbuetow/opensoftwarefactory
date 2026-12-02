import os


def read_bad() -> tuple[str, str, str, str]:
    # ruleid: python.no-env-fallback
    a = os.getenv("PORT", "8080")
    # ruleid: python.no-env-fallback
    b = os.getenv("PORT", default="8080")
    # ruleid: python.no-env-fallback
    c = os.environ.get("BLOBSTORE_URL", "http://blobstore:8080")
    # ruleid: python.no-env-fallback
    d = os.environ.get("CONFIG_PATH", "")
    return a, b, c, d


def required_env(name: str) -> str:
    # ok: python.no-env-fallback
    value = os.environ.get(name)
    if value is None or not value.strip():
        raise ValueError(f"{name} is required")
    return value.strip()


def direct_getenv(name: str) -> str | None:
    # ok: python.no-env-fallback
    return os.getenv(name)
