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

# Step token budget. vLLM reserves sliding-window KV per in-flight request for
# window - 1 + 2 x this budget (async scheduling runs two batches), and
# scheduler_reserve_full_isl makes every admission pay that reservation. At the
# default 8192 the 48 short-conv groups reserve 52,320 of the 261,863 KV blocks
# (13.4 GiB) per in-flight request, which caps a 1M-token request at 1.91
# concurrent; 2048 caps it at 2.78 with no measured decode cost.
if [ "${MAX_NUM_BATCHED_TOKENS:-0}" -gt 0 ]; then
    set -- "$@" --max-num-batched-tokens "$MAX_NUM_BATCHED_TOKENS"
fi

# Cap one request's prefill chunk so several long prefills share the budget
# instead of one 256K-token prefill taking every step until it finishes.
if [ "${LONG_PREFILL_TOKEN_THRESHOLD:-0}" -gt 0 ]; then
    set -- "$@" --long-prefill-token-threshold "$LONG_PREFILL_TOKEN_THRESHOLD"
fi
exec vllm serve "$@"
