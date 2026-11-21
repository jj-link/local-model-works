"""Give Inkling 2 Mini's DSpark draft an SM120-capable KV-cache write.

The pinned x86_64 vllm/vllm-openai:inkling-2-mini image compiles vLLM's CUDA
cache ops for sm_100 only, so reshape_and_cache_flash has no kernel image for
SM120 and DSpark fails during warmup on an RTX PRO 6000
(https://github.com/vllm-project/vllm/issues/69081). This rewrites only the
draft's _write_kv in the image's own dspark.py, in the writable container
layer, after checking the exact file that the image digest pins.
"""

import hashlib
import pathlib
import sys

TARGET = pathlib.Path(
    "/usr/local/lib/python3.14/dist-packages/vllm/models/inkling2/nvidia/dspark.py"
)
ORIGINAL_SHA256 = "4f015dc1efe9d3df9a9d4a1a3143e264d6304c788beb444a563910064e26f7f9"
PATCHED_SHA256 = "aca0daa934cc00e1b7a2d98a5619f05c3247065627c3650dd1cffa994b4ce7cf"

ORIGINAL = """\
    def _write_kv(
        self, k: torch.Tensor, v: torch.Tensor, slot_mapping: torch.Tensor
    ) -> None:
        impl = cast(FlashAttentionImpl, self.attn.impl)
        impl.do_kv_cache_update(self.attn, k, v, self.attn.kv_cache, slot_mapping)
"""

REPLACEMENT = """\
    def _write_kv(
        self, k: torch.Tensor, v: torch.Tensor, slot_mapping: torch.Tensor
    ) -> None:
        # Local Model Works SM120 patch (vLLM #69081): the image's
        # reshape_and_cache_flash is sm_100-only. Scatter into the
        # (blocks, kv_heads, page, 2 * head_dim) cache instead; padded slots
        # (-1) land in the reserved null block 0.
        key_cache, value_cache = self.attn.kv_cache.transpose(1, 2).split(
            self.head_dim, dim=-1
        )
        if key_cache.dtype != k.dtype:
            raise ValueError(
                f"Inkling2 DSpark SM120 KV write needs a {k.dtype} draft cache, "
                f"not {key_cache.dtype}"
            )
        n = min(k.shape[0], slot_mapping.shape[0])
        slots = slot_mapping[:n].long().clamp_min(0)
        page = key_cache.shape[1]
        blocks, offsets = slots // page, slots % page
        key_cache[blocks, offsets] = k[:n]
        value_cache[blocks, offsets] = v[:n]
"""


def patch(target: pathlib.Path) -> str:
    data = target.read_bytes()
    digest = hashlib.sha256(data).hexdigest()
    if digest == PATCHED_SHA256:
        return "already patched"
    if digest != ORIGINAL_SHA256:
        raise SystemExit(f"{target}: unexpected sha256 {digest}; not patching")
    text = data.decode("utf-8")
    if text.count(ORIGINAL) != 1:
        raise SystemExit(f"{target}: _write_kv not found exactly once")
    patched = text.replace(ORIGINAL, REPLACEMENT).encode("utf-8")
    if hashlib.sha256(patched).hexdigest() != PATCHED_SHA256:
        raise SystemExit(f"{target}: patched content does not match the review")
    target.write_bytes(patched)
    # Never let previously compiled bytecode stand in for the patched source.
    for cached in (target.parent / "__pycache__").glob(f"{target.stem}.*.pyc"):
        cached.unlink()
    return "patched"


if __name__ == "__main__":
    print(f"sm120_dspark_kv: {patch(TARGET)}", file=sys.stderr)
