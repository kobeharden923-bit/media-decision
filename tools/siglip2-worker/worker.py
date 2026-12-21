#!/usr/bin/env python3
"""Long-lived local SigLIP 2 embedding worker (100% offline JSON Lines IPC).

Reads one JSON command per line on stdin and writes exactly one JSON response
per command on stdout. All diagnostics go to stderr so stdout stays valid JSONL.
"""
import argparse
import base64
import json
import os
import struct
import sys
import time
import traceback

os.environ["HF_HUB_OFFLINE"] = "1"
os.environ["TRANSFORMERS_OFFLINE"] = "1"
os.environ["TOKENIZERS_PARALLELISM"] = "false"

DEFAULT_MODEL_DIR = "/Users/chen/CindyProjects/siglip2-embed/model"
DEFAULT_MODEL_ID = "siglip2-base-patch16-256"


def log(msg):
    sys.stderr.write(str(msg) + "\n")
    sys.stderr.flush()


def b64_float32_le(values):
    vals = [float(v) for v in values]
    return base64.b64encode(struct.pack("<%df" % len(vals), *vals)).decode("ascii")


class SigLIP2Worker:
    def __init__(self, model_dir, model_id):
        import torch
        from transformers import AutoModel, AutoProcessor

        self.torch = torch
        self.model_dir = model_dir
        self.model_id = model_id
        self.device = "mps" if torch.backends.mps.is_available() else "cpu"
        self.dtype = torch.float16 if self.device == "mps" else torch.float32
        self.model = None
        self.processor = None
        self.dim = 768
        self.logit_scale = 1.0
        self.logit_bias = 0.0
        self._load()

    def _load(self):
        torch = self.torch
        from transformers import AutoModel, AutoProcessor

        t0 = time.time()
        if not os.path.isdir(self.model_dir):
            raise RuntimeError("model directory not found: %s" % self.model_dir)
        kwargs = {"local_files_only": True}
        try:
            model = AutoModel.from_pretrained(self.model_dir, dtype=self.dtype, **kwargs)
        except TypeError:
            model = AutoModel.from_pretrained(self.model_dir, torch_dtype=self.dtype, **kwargs)
        model = model.to(self.device).eval()
        processor = AutoProcessor.from_pretrained(self.model_dir, **kwargs)
        self.model = model
        self.processor = processor
        self.dim = self._infer_dim(model)
        try:
            if hasattr(model, "logit_scale"):
                self.logit_scale = float(model.logit_scale.detach().float().exp().item())
            if hasattr(model, "logit_bias"):
                self.logit_bias = float(model.logit_bias.detach().float().item())
        except Exception as exc:  # pragma: no cover - defensive for model variants
            log("warning: failed to read logit scale/bias: %s" % exc)
        log("loaded SigLIP2 model=%s device=%s dtype=%s dim=%d scale=%.6f bias=%.6f in %.2fs" % (
            self.model_id, self.device, str(self.dtype), self.dim, self.logit_scale, self.logit_bias, time.time() - t0))

    def _infer_dim(self, model):
        cfg = getattr(model, "config", None)
        holders = [cfg]
        if cfg is not None:
            holders.extend([getattr(cfg, "text_config", None), getattr(cfg, "vision_config", None)])
        for holder in holders:
            if holder is None:
                continue
            for attr in ("projection_dim", "hidden_size", "embed_dim"):
                val = getattr(holder, attr, None)
                if isinstance(val, int) and val > 0:
                    return val
        for attr in ("text_model", "vision_model"):
            sub = getattr(model, attr, None)
            sub_cfg = getattr(sub, "config", None)
            if sub_cfg is not None:
                val = getattr(sub_cfg, "hidden_size", None)
                if isinstance(val, int) and val > 0:
                    return val
        return 768

    def _forward_images(self, images):
        torch = self.torch
        inp = self.processor(images=images, return_tensors="pt").to(self.device)
        if self.dtype == torch.float16:
            inp = {k: (v.half() if getattr(v, "dtype", None) == torch.float32 else v) for k, v in inp.items()}
        with torch.inference_mode():
            out = self.model.get_image_features(**inp)
        if not isinstance(out, torch.Tensor):
            out = out.pooler_output
        return out.detach().float().cpu()

    def _forward_texts(self, texts):
        torch = self.torch
        inp = self.processor(
            text=texts, padding="max_length", truncation=True, max_length=64, return_tensors="pt"
        ).to(self.device)
        if self.dtype == torch.float16:
            inp = {k: (v.half() if getattr(v, "dtype", None) == torch.float32 else v) for k, v in inp.items()}
        with torch.inference_mode():
            out = self.model.get_text_features(**inp)
        if not isinstance(out, torch.Tensor):
            out = out.pooler_output
        return out.detach().float().cpu()

    @staticmethod
    def _l2_normalize(vec):
        norm = float(vec.norm().item())
        if norm > 0:
            vec = vec / norm
        return vec

    def _encode_vec(self, vec):
        vec = self._l2_normalize(vec.detach().float().cpu())
        vals = vec.tolist()
        return b64_float32_le(vals)

    def handle_ping(self, req_id):
        return {
            "id": req_id, "ok": True, "model_id": self.model_id,
            "device": self.device, "dim": self.dim,
            "logit_scale": self.logit_scale, "logit_bias": self.logit_bias,
        }

    def handle_embed_images(self, req_id, req):
        t0 = time.time()
        items = req.get("items") or []
        try:
            batch_size = int(req.get("batch_size") or 16)
        except (TypeError, ValueError):
            batch_size = 16
        batch_size = max(1, min(64, batch_size))
        from PIL import Image

        results = [None] * len(items)
        decoded = []  # (item_index, key, list[PIL.Image])
        for idx, raw_item in enumerate(items):
            key = ""
            if isinstance(raw_item, dict):
                key = str(raw_item.get("key", ""))
            try:
                paths = raw_item.get("paths") if isinstance(raw_item, dict) else None
                if not isinstance(paths, list) or not paths:
                    raise ValueError("paths is empty")
                frames = []
                last_err = None
                for path in paths[:4]:
                    if not isinstance(path, str) or not path:
                        continue
                    try:
                        with Image.open(path) as im:
                            frames.append(im.convert("RGB").copy())
                    except Exception as exc:
                        last_err = exc
                if not frames:
                    raise ValueError("no valid image frames: %s" % (last_err or "unknown error"))
                decoded.append((idx, key, frames))
            except Exception as exc:
                results[idx] = {"key": key, "ok": False, "error": str(exc)}

        # Flatten valid frames and run batched image inference, then average and
        # re-normalize each item's multi-frame vector in float32.
        flat = []  # (item_idx, key, PIL.Image)
        for item_idx, key, frames in decoded:
            for im in frames:
                flat.append((item_idx, key, im))
        vectors_by_item = {}
        flat_ok = True
        pos = 0
        while pos < len(flat):
            chunk = flat[pos:pos + batch_size]
            pos += len(chunk)
            imgs = [x[2] for x in chunk]
            try:
                embs = self._forward_images(imgs)
            except Exception as batch_exc:
                # Isolate a problematic frame instead of failing the whole request.
                embs = []
                for im in imgs:
                    try:
                        one = self._forward_images([im])
                        embs.append(one[0])
                    except Exception as exc:
                        log("warning: single image embed failed: %s" % exc)
                        embs.append(None)
                if all(e is None for e in embs):
                    log("batch image embed failed: %s" % batch_exc)
                    flat_ok = False
                    break
            for (item_idx, _key, _im), emb in zip(chunk, embs):
                if emb is None:
                    continue
                vectors_by_item.setdefault(item_idx, []).append(emb)
        if not flat_ok:
            # Model-level failure: report per-item failure but keep protocol ok.
            for item_idx, key, _frames in decoded:
                results[item_idx] = {"key": key, "ok": False, "error": "image embedding failed"}
        else:
            for item_idx, key, _frames in decoded:
                vecs = vectors_by_item.get(item_idx) or []
                if not vecs:
                    results[item_idx] = {"key": key, "ok": False, "error": "image embedding failed"}
                    continue
                try:
                    avg = vecs[0]
                    for v in vecs[1:]:
                        avg = avg + v
                    avg = avg / float(len(vecs))
                    encoded = self._encode_vec(avg)
                    results[item_idx] = {"key": key, "ok": True, "dim": self.dim, "vec_b64": encoded}
                except Exception as exc:
                    results[item_idx] = {"key": key, "ok": False, "error": str(exc)}
        return {
            "id": req_id, "ok": True, "model_id": self.model_id, "dim": self.dim,
            "results": [r if r is not None else {"key": "", "ok": False, "error": "missing item"} for r in results],
            "latency_ms": int(round((time.time() - t0) * 1000)),
        }

    def handle_embed_texts(self, req_id, req):
        t0 = time.time()
        texts = req.get("texts") or []
        if not isinstance(texts, list):
            raise ValueError("texts must be a list")
        vecs = []
        chunk_size = 16
        for pos in range(0, len(texts), chunk_size):
            chunk = [str(t or "") for t in texts[pos:pos + chunk_size]]
            embs = self._forward_texts(chunk)
            for i in range(embs.shape[0]):
                vecs.append(self._encode_vec(embs[i]))
        return {
            "id": req_id, "ok": True, "model_id": self.model_id,
            "dim": self.dim, "vecs_b64": vecs,
            "logit_scale": self.logit_scale, "logit_bias": self.logit_bias,
            "latency_ms": int(round((time.time() - t0) * 1000)),
        }

    def dispatch(self, req):
        req_id = str(req.get("id", "")) if isinstance(req, dict) else ""
        if not isinstance(req, dict):
            return {"id": "", "ok": False, "error": "request must be a JSON object"}
        op = req.get("op")
        try:
            if op == "ping":
                return self.handle_ping(req_id)
            if op == "embed_images":
                return self.handle_embed_images(req_id, req)
            if op == "embed_texts":
                return self.handle_embed_texts(req_id, req)
            return {"id": req_id, "ok": False, "error": "unknown op: %s" % op}
        except Exception as exc:
            log("request %s (%s) failed: %s\n%s" % (req_id, op, exc, traceback.format_exc()))
            return {"id": req_id, "ok": False, "error": str(exc)}


def write_response(obj):
    line = json.dumps(obj, ensure_ascii=False, separators=(",", ":"))
    sys.stdout.write(line + "\n")
    sys.stdout.flush()


def main():
    parser = argparse.ArgumentParser(description="Local offline SigLIP 2 JSONL embedding worker")
    parser.add_argument("--model-dir", default=os.environ.get("DECISION_SIGLIP2_MODEL", DEFAULT_MODEL_DIR))
    parser.add_argument("--model-id", default=os.environ.get("DECISION_SIGLIP2_MODEL_ID", DEFAULT_MODEL_ID))
    args = parser.parse_args()
    model_dir = os.path.abspath(os.path.expanduser(args.model_dir))
    try:
        worker = SigLIP2Worker(model_dir, args.model_id)
    except Exception as exc:
        log("failed to start SigLIP2 worker: %s\n%s" % (exc, traceback.format_exc()))
        sys.exit(1)
    for raw_line in sys.stdin:
        line = raw_line.strip()
        if not line:
            continue
        try:
            req = json.loads(line)
        except Exception as exc:
            write_response({"id": "", "ok": False, "error": "invalid JSON: %s" % exc})
            continue
        write_response(worker.dispatch(req))


if __name__ == "__main__":
    main()
