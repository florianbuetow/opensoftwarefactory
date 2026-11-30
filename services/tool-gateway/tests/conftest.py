import os
import sys
from pathlib import Path

sys.path.insert(0, str(Path(__file__).parent.parent))
os.environ.setdefault("CONFIG_PATH", str(Path(__file__).resolve().parents[3] / "infra/kubernetes/base/tool-gateway/config.yaml"))
