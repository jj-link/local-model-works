#!/bin/sh
set -eu

MODEL="$1"
WHEEL="$2"
shift 2

# The pinned image's vLLM extensions are sm_100-only. Install the matching
# multi-arch wheel (same vLLM commit) over them; the Humming extension and
# torch stay as the image built them. The artifact mount name is not a
# valid wheel filename, so copy it to the canonical name first.
WHL=/tmp/vllm-0.34.0rc1.dev1126+g7e792e6e1-cp38-abi3-manylinux_2_28_x86_64.whl
cp "$WHEEL" "$WHL"
pip install --no-deps --force-reinstall --no-cache-dir \
    --break-system-packages "$WHL"

# Replace the wheel's pre-#69165 Inkling2 source with the patched tree:
#   - #69165: Inkling2Loop attention / MoE / CT expert path
#   - #69141: compressed-tensors W4A16 loading for the routed experts
#   - local: E4M3 KV allowed on SM89 (the prologue cast_store and the
#     attention kernel already handle it) and the dspark config fix.
rm -rf /tmp/inkling2-overlay
mkdir -p /tmp/inkling2-overlay
tar --no-same-owner -xzf /lmw/assets/inkling2-overlay.tar.gz -C /tmp/inkling2-overlay
python3 /lmw/assets/patch_inkling2.py

# The target loader globs every *.safetensors in the model directory. The
# checkpoint ships mtp.safetensors (the DSpark drafter), which is not part of
# the target weights and whose fuse_weight the loader rejects. Serve a
# symlink farm without it; DSpark is not configured.
rm -rf /tmp/model
mkdir -p /tmp/model
for entry in "$MODEL"/*; do
    name=$(basename "$entry")
    [ "$name" = "mtp.safetensors" ] && continue
    ln -s "$entry" "/tmp/model/$name"
done

# Chunked-prefill budget: vLLM reserves sliding-window KV per admission for
# window - 1 + 2x this budget; the 48 short-conv groups make that reservation
# the difference between a 256K request fitting and not.
if [ "${MAX_NUM_BATCHED_TOKENS:-0}" -gt 0 ]; then
    set -- "$@" --max-num-batched-tokens "$MAX_NUM_BATCHED_TOKENS"
fi
if [ "${LONG_PREFILL_TOKEN_THRESHOLD:-0}" -gt 0 ]; then
    set -- "$@" --long-prefill-token-threshold "$LONG_PREFILL_TOKEN_THRESHOLD"
fi

# CUDA graphs capture the decode launches of the 48 layer visits. Measured
# on the 4090: 92.7 tok/s short (eager 23.6), 73.5 at 32K, 82.3 at 236K
# (eager 15.4); the graph pool is 344,301 tokens, still 1.31x at 262144.
# --enforce-eager is intentionally absent.
exec vllm serve /tmp/model \
    -cc.mode=none -cc.cudagraph_mode=piecewise \
    --limit-mm-per-prompt '{"image":0}' \
    --disable-log-requests \
    "$@"
