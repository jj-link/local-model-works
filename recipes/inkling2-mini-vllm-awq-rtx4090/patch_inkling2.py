#!/usr/bin/env python3
"""Install the patched Inkling2 model source into the wheel's vLLM package."""
import os
import shutil
import subprocess
import sys

SITE = subprocess.check_output(
    [sys.executable, "-c", "import vllm, os; print(os.path.dirname(vllm.__file__))"],
    text=True,
).strip()
SRC = "/tmp/inkling2-overlay/vllm/models/inkling2"
DST = os.path.join(SITE, "models", "inkling2")
if not os.path.isdir(SRC):
    sys.exit(f"patched Inkling2 source missing at {SRC}")
if not os.path.isdir(os.path.dirname(DST)):
    sys.exit(f"vLLM package has no models directory: {os.path.dirname(DST)}")
shutil.rmtree(DST, ignore_errors=True)
shutil.copytree(SRC, DST, ignore=shutil.ignore_patterns("__pycache__", "*.pyc"))
print(f"installed patched Inkling2 source into {DST}", flush=True)
