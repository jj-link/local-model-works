#!/bin/sh
set -eu

# The pinned x86_64 image has no SM120 build of vLLM's KV-cache write, which
# DSpark's draft uses. Patch the image's own dspark.py in the writable layer.
python3 /lmw/assets/sm120_dspark_kv.py

# The reference KV_GIB: a nonzero value sets an exact KV pool in bytes, which
# vLLM sizes in place of gpu-memory-utilization.
if [ "$KV_CACHE_GIB" -gt 0 ]; then
    set -- "$@" --kv-cache-memory-bytes "$((KV_CACHE_GIB * 1073741824))"
fi
exec vllm serve "$@"
