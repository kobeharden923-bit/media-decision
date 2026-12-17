#!/usr/bin/env python3
"""Local server for Local Decision Studio.

- Serves local_decision_studio.html
- Proxies /proxy/v1/* to magpie (default http://127.0.0.1:3425) with CORS headers
- Scans local media folders, caches screening results and generated previews
- Provides safe quarantine (move / restore / permanent delete) APIs for local files

Usage:
    python3 serve.py [--port 8787] [--magpie http://127.0.0.1:3425] [--token magpie]
"""
import argparse
import base64
import hashlib
import json
import mimetypes
import os
import re
import shutil
import socketserver
import subprocess
import sys
import threading
import uuid
from datetime import datetime
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
from pathlib import Path
from urllib import error as urlerror
from urllib import request as urlrequest
from urllib.parse import parse_qs, urlsplit

ROOT = Path(__file__).resolve().parent
HTML_FILE = ROOT / "local_decision_studio.html"
STATE_DIR = ROOT / ".decision_studio"
CACHE_FILE = STATE_DIR / "cache.json"
PREVIEW_DIR = STATE_DIR / "previews"
TRASH_DIR_NAME = ".decision_studio_trash"

IMAGE_EXTS = {".jpg", ".jpeg", ".png", ".gif", ".webp", ".bmp", ".heic", ".heif", ".tif", ".tiff"}
VIDEO_EXTS = {".mp4", ".mov", ".m4v", ".webm", ".mkv", ".avi", ".3gp", ".mts", ".m2ts"}
MEDIA_EXTS = IMAGE_EXTS | VIDEO_EXTS

CACHE_LOCK = threading.Lock()
PREVIEW_LOCK = threading.Lock()


# ---------------------------------------------------------------------------
# Small helpers
# ---------------------------------------------------------------------------
def now_iso():
    return datetime.now().astimezone().isoformat(timespec="seconds")


def path_within(child: Path, parent: Path) -> bool:
    try:
        child.relative_to(parent)
        return True
    except ValueError:
        return False


def normalize_root(raw: str) -> Path:
    p = Path(os.path.expanduser(str(raw))).resolve()
    if not p.exists():
        raise FileNotFoundError(f"目录不存在: {p}")
    if not p.is_dir():
        raise NotADirectoryError(f"不是目录: {p}")
    return p


def unique_path(dest: Path) -> Path:
    if not dest.exists():
        return dest
    parent, stem, suffix = dest.parent, dest.stem, dest.suffix
    i = 1
    while True:
        candidate = parent / f"{stem} ({i}){suffix}"
        if not candidate.exists():
            return candidate
        i += 1


def write_json_atomic(path: Path, obj) -> None:
    path.parent.mkdir(parents=True, exist_ok=True)
    tmp = path.with_name(path.name + f".tmp-{os.getpid()}-{threading.get_ident()}")
    tmp.write_text(json.dumps(obj, ensure_ascii=False, indent=1), encoding="utf-8")
    tmp.replace(path)


def read_cache_unlocked() -> dict:
    try:
        data = json.loads(CACHE_FILE.read_text(encoding="utf-8"))
        if isinstance(data, dict):
            data.setdefault("version", 1)
            data.setdefault("roots", {})
            data.setdefault("history", [])
            return data
    except Exception:
        pass
    return {"version": 1, "roots": {}, "history": []}


def remember_root(cache: dict, root_str: str) -> None:
    hist = [h for h in cache.get("history", []) if h != root_str]
    hist.insert(0, root_str)
    cache["history"] = hist[:20]


def remove_cache_entries(root_str: str, paths) -> None:
    if not paths:
        return
    with CACHE_LOCK:
        cache = read_cache_unlocked()
        files = cache.get("roots", {}).get(root_str, {}).get("files", {})
        changed = False
        for p in paths:
            if p in files:
                files.pop(p, None)
                changed = True
        if changed:
            write_json_atomic(CACHE_FILE, cache)


def scan_media(root: Path, exclude_dirs=None):
    excludes = {str(x).strip().strip("/") for x in (exclude_dirs or []) if str(x).strip()}
    files = []
    for dirpath, dirnames, filenames in os.walk(root, followlinks=False):
        current = Path(dirpath)
        kept_dirs = []
        for d in sorted(dirnames):
            if d.startswith("."):
                continue
            rel_d = str((current / d).relative_to(root))
            if d in excludes or rel_d in excludes:
                continue
            kept_dirs.append(d)
        dirnames[:] = kept_dirs
        for fname in sorted(filenames):
            if fname.startswith("."):
                continue
            ext = Path(fname).suffix.lower()
            if ext not in MEDIA_EXTS:
                continue
            full = current / fname
            try:
                if full.is_symlink():
                    continue
                st = full.stat()
            except OSError:
                continue
            if not full.is_file():
                continue
            files.append({
                "path": str(full),
                "rel_path": str(full.relative_to(root)),
                "name": fname,
                "type": "video" if ext in VIDEO_EXTS else "image",
                "size": st.st_size,
                "mtime": st.st_mtime,
            })
    files.sort(key=lambda x: x["rel_path"].lower())
    return files


# ---------------------------------------------------------------------------
# Preview / frame generation (cached)
# ---------------------------------------------------------------------------
def _scale_filter(max_width: int) -> str:
    return f"scale='min({max_width},iw)':-2"


def ensure_preview_frames(path: Path, max_width: int, count: int):
    """Return (cache_dir, meta) for an image/video preview; generate on first use."""
    max_width = max(128, min(1280, int(max_width or 512)))
    count = max(1, min(8, int(count or 1)))
    st = path.stat()
    key_src = f"{path}|{st.st_size}|{st.st_mtime_ns}|{max_width}|{count}"
    key = hashlib.sha1(key_src.encode("utf-8")).hexdigest()[:24]
    cache_dir = PREVIEW_DIR / key
    meta_path = cache_dir / "meta.json"

    with PREVIEW_LOCK:
        if meta_path.exists():
            try:
                meta = json.loads(meta_path.read_text(encoding="utf-8"))
                frame_files = [cache_dir / f"{i}.jpg" for i in range(meta["frame_count"])]
                if frame_files and all(f.exists() for f in frame_files):
                    return cache_dir, meta
            except Exception:
                pass

        cache_dir.mkdir(parents=True, exist_ok=True)
        for old in cache_dir.glob("*.jpg"):
            old.unlink(missing_ok=True)

        ffmpeg = shutil.which("ffmpeg")
        ffprobe = shutil.which("ffprobe")
        is_video = path.suffix.lower() in VIDEO_EXTS
        duration = None
        frame_count = 1 if not is_video else count
        frame_files = []

        if ffmpeg:
            if is_video and ffprobe:
                try:
                    out = subprocess.run(
                        [ffprobe, "-v", "error", "-show_entries", "format=duration", "-of",
                         "default=nw=1:nk=1", str(path)],
                        capture_output=True, text=True, timeout=30,
                    )
                    if out.returncode == 0 and out.stdout.strip():
                        duration = float(out.stdout.strip())
                except Exception:
                    duration = None

            for i in range(frame_count):
                out_file = cache_dir / f"{i}.jpg"
                if is_video:
                    dur = duration if duration and duration > 0 else 1.0
                    t = dur * ((i + 0.5) / frame_count)
                    cmd = [ffmpeg, "-y", "-v", "error", "-ss", f"{t:.3f}", "-i", str(path),
                           "-frames:v", "1", "-vf", _scale_filter(max_width), "-q:v", "4", str(out_file)]
                else:
                    cmd = [ffmpeg, "-y", "-v", "error", "-i", str(path), "-frames:v", "1",
                           "-vf", _scale_filter(max_width), "-q:v", "3", str(out_file)]
                try:
                    proc = subprocess.run(cmd, capture_output=True, text=True, timeout=120)
                except Exception as exc:
                    proc = None
                    err_text = str(exc)
                else:
                    err_text = (proc.stderr or "").strip()
                if proc and proc.returncode == 0 and out_file.exists() and out_file.stat().st_size > 0:
                    frame_files.append(out_file.name)
                else:
                    # Fallback for images on macOS: sips
                    if not is_video and i == 0 and shutil.which("sips"):
                        try:
                            sips = subprocess.run(
                                ["sips", "-Z", str(max_width), "-s", "format", "jpeg", str(path), "--out", str(out_file)],
                                capture_output=True, text=True, timeout=60,
                            )
                            if sips.returncode == 0 and out_file.exists() and out_file.stat().st_size > 0:
                                frame_files.append(out_file.name)
                                continue
                        except Exception:
                            pass
                    raise RuntimeError(f"生成预览失败: {err_text or 'ffmpeg error'}")
        else:
            if is_video:
                raise RuntimeError("未找到 ffmpeg，无法抽取视频关键帧")
            sips = shutil.which("sips")
            if not sips:
                raise RuntimeError("未找到 ffmpeg / sips，无法生成图片预览")
            out_file = cache_dir / "0.jpg"
            proc = subprocess.run(
                [sips, "-Z", str(max_width), "-s", "format", "jpeg", str(path), "--out", str(out_file)],
                capture_output=True, text=True, timeout=60,
            )
            if proc.returncode != 0 or not out_file.exists():
                raise RuntimeError(f"生成图片预览失败: {proc.stderr.strip()}")
            frame_files.append(out_file.name)

        actual_count = len(frame_files)
        meta = {
            "path": str(path),
            "type": "video" if is_video else "image",
            "duration": duration,
            "max_width": max_width,
            "frame_count": actual_count,
            "created_at": now_iso(),
        }
        write_json_atomic(meta_path, meta)
        return cache_dir, meta


def frames_as_data_urls(cache_dir: Path, meta: dict):
    frames = []
    for i in range(meta["frame_count"]):
        data = (cache_dir / f"{i}.jpg").read_bytes()
        frames.append("data:image/jpeg;base64," + base64.b64encode(data).decode("ascii"))
    return frames


# ---------------------------------------------------------------------------
# Trash manifest helpers
# ---------------------------------------------------------------------------
def trash_root_for(root: Path) -> Path:
    return root / TRASH_DIR_NAME


def read_manifest(batch_dir: Path):
    p = batch_dir / "manifest.json"
    try:
        return json.loads(p.read_text(encoding="utf-8"))
    except Exception:
        return None


def write_manifest(batch_dir: Path, manifest: dict) -> None:
    write_json_atomic(batch_dir / "manifest.json", manifest)


def clean_empty_trash_dirs(trash_root: Path) -> None:
    if not trash_root.exists():
        return
    for batch in trash_root.iterdir():
        if not batch.is_dir():
            continue
        manifest = read_manifest(batch)
        if manifest is None:
            continue
        for dirpath, dirnames, filenames in os.walk(batch, topdown=False):
            dp = Path(dirpath)
            if dp == batch:
                continue
            try:
                if not any(dp.iterdir()):
                    dp.rmdir()
            except OSError:
                pass


# ---------------------------------------------------------------------------
# HTTP server
# ---------------------------------------------------------------------------
class LocalServer(ThreadingHTTPServer):
    daemon_threads = True
    allow_reuse_address = True

    def server_bind(self):
        # Avoid HTTPServer's socket.getfqdn(), which can block on DNS lookups.
        socketserver.TCPServer.server_bind(self)
        host, port = self.server_address[:2]
        self.server_name = str(host)
        self.server_port = port


class Handler(BaseHTTPRequestHandler):
    protocol_version = "HTTP/1.1"

    def log_message(self, fmt, *args):
        sys.stderr.write("[studio] %s - %s\n" % (self.address_string(), fmt % args))

    # ---- response helpers ----
    def _cors_headers(self):
        self.send_header("Access-Control-Allow-Origin", "*")
        self.send_header("Access-Control-Allow-Methods", "GET, POST, OPTIONS")
        self.send_header("Access-Control-Allow-Headers", "Content-Type, Authorization, X-Api-Key")
        self.send_header("Access-Control-Max-Age", "600")

    def _send(self, code, body=b"", content_type="application/json; charset=utf-8", extra=None):
        if isinstance(body, str):
            body = body.encode("utf-8")
        self.send_response(code)
        if code != 204:
            self.send_header("Content-Type", content_type)
        self.send_header("Content-Length", str(len(body)))
        self._cors_headers()
        if extra:
            for key, value in extra.items():
                if value is not None:
                    self.send_header(key, value)
        self.send_header("Connection", "close")
        self.end_headers()
        if self.command != "HEAD" and body:
            self.wfile.write(body)
        self.close_connection = True

    def _json(self, code, obj, extra=None):
        self._send(code, json.dumps(obj, ensure_ascii=False), extra=extra)

    def _error(self, code, message, err_type="error"):
        self._json(code, {"error": {"message": message, "type": err_type}})

    def _read_json_body(self):
        try:
            length = int(self.headers.get("Content-Length", "0"))
        except ValueError:
            length = 0
        raw = self.rfile.read(length) if length > 0 else b""
        if not raw:
            return {}
        return json.loads(raw.decode("utf-8"))

    def _query(self):
        qs = urlsplit(self.path).query
        return {k: v[0] for k, v in parse_qs(qs).items()}

    # ---- authorization helpers ----
    def _allowed_roots(self):
        return self.server.allowed_roots

    def _require_root(self, raw_root: str) -> Path:
        root = normalize_root(raw_root)
        with self.server.allowed_roots_lock:
            allowed = {str(r) for r in self._allowed_roots()}
        if str(root) not in allowed:
            raise PermissionError(f"目录尚未授权，请先扫描该目录: {root}")
        return root

    def _authorize_path(self, raw_path: str, root: Path) -> Path:
        p = Path(os.path.expanduser(str(raw_path))).resolve()
        if not path_within(p, root):
            raise PermissionError(f"路径不在已选目录内: {p}")
        if path_within(p, trash_root_for(root)):
            raise PermissionError("不允许直接操作隔离区路径")
        return p

    # ---- static / health ----
    def do_OPTIONS(self):
        self._send(204)

    def do_HEAD(self):
        self.do_GET()

    def do_GET(self):
        path = urlsplit(self.path).path
        try:
            if path in ("/", "/index.html", "/local_decision_studio.html"):
                try:
                    data = HTML_FILE.read_bytes()
                except OSError as exc:
                    self._send(500, f"cannot read {HTML_FILE}: {exc}", "text/plain; charset=utf-8")
                    return
                self._send(200, data, "text/html; charset=utf-8")
                return
            if path == "/health":
                self._json(200, {"ok": True, "magpie": self.server.magpie_base})
                return
            if path == "/api/history":
                with CACHE_LOCK:
                    cache = read_cache_unlocked()
                self._json(200, {"history": cache.get("history", [])[:20]})
                return
            if path == "/api/thumb":
                self._handle_thumb()
                return
            if path == "/api/media":
                self._handle_media()
                return
            if path == "/api/trash/list":
                self._handle_trash_list()
                return
            if path == "/favicon.ico":
                self._send(204)
                return
            self._error(404, "not found", "not_found")
        except PermissionError as exc:
            self._error(403, str(exc), "permission_error")
        except FileNotFoundError as exc:
            self._error(404, str(exc), "not_found")
        except Exception as exc:
            self._error(500, str(exc))

    def do_POST(self):
        path = urlsplit(self.path).path
        if path == "/proxy" or path.startswith("/proxy/"):
            self._handle_proxy(path)
            return
        try:
            if path == "/api/scan":
                self._handle_scan()
                return
            if path == "/api/cache":
                self._handle_cache_save()
                return
            if path == "/api/frames":
                self._handle_frames()
                return
            if path == "/api/trash":
                self._handle_trash()
                return
            if path == "/api/restore":
                self._handle_restore()
                return
            if path == "/api/purge":
                self._handle_purge()
                return
            if path == "/api/duplicates":
                self._handle_duplicates()
                return
            self._error(404, "not found", "not_found")
        except PermissionError as exc:
            self._error(403, str(exc), "permission_error")
        except FileNotFoundError as exc:
            self._error(404, str(exc), "not_found")
        except Exception as exc:
            self._error(500, str(exc))

    # ---- proxy ----
    def _handle_proxy(self, path):
        target = path[len("/proxy"):] or "/"
        if not target.startswith("/v1/"):
            self._error(403, "proxy only forwards /v1/* paths")
            return
        try:
            length = int(self.headers.get("Content-Length", "0"))
        except ValueError:
            length = 0
        body = self.rfile.read(length) if length > 0 else b""
        headers = {
            "Content-Type": self.headers.get("Content-Type", "application/json"),
            "Accept": self.headers.get("Accept", "application/json"),
        }
        auth = self.headers.get("Authorization")
        if auth:
            headers["Authorization"] = auth
        elif self.headers.get("x-api-key"):
            headers["x-api-key"] = self.headers.get("x-api-key")
        elif self.server.token:
            headers["Authorization"] = f"Bearer {self.server.token}"

        req = urlrequest.Request(self.server.magpie_base + target, data=body, headers=headers, method="POST")
        try:
            with urlrequest.urlopen(req, timeout=180) as resp:
                payload = resp.read()
                extra = {}
                for key in ("X-Magpie-Model", "X-Magpie-Provider"):
                    if resp.headers.get(key):
                        extra[key] = resp.headers.get(key)
                self._send(
                    resp.status, payload,
                    resp.headers.get("Content-Type", "application/json; charset=utf-8"),
                    extra,
                )
        except urlerror.HTTPError as exc:
            payload = exc.read()
            self._send(
                exc.code, payload,
                exc.headers.get("Content-Type", "application/json; charset=utf-8") if exc.headers else "application/json; charset=utf-8",
            )
        except Exception as exc:  # noqa: BLE001
            sys.stderr.write(f"[studio] proxy error: {exc}\n")
            self._error(502, f"无法连接 magpie ({self.server.magpie_base}): {exc}")

    # ---- scan / cache ----
    def _handle_scan(self):
        body = self._read_json_body()
        root = normalize_root(body.get("root", ""))
        with self.server.allowed_roots_lock:
            self.server.allowed_roots.add(root)
        exclude_dirs = body.get("exclude_dirs") or []
        if isinstance(exclude_dirs, str):
            exclude_dirs = re.split(r"[,，\n]+", exclude_dirs)
        files = scan_media(root, exclude_dirs)
        root_str = str(root)
        with CACHE_LOCK:
            cache = read_cache_unlocked()
            remember_root(cache, root_str)
            root_entry = cache.setdefault("roots", {}).setdefault(root_str, {"files": {}})
            cached_files = root_entry.get("files", {})
            current_paths = {f["path"] for f in files}
            stale = [p for p in list(cached_files.keys()) if p not in current_paths]
            for p in stale:
                cached_files.pop(p, None)
            write_json_atomic(CACHE_FILE, cache)

        cached_count = 0
        for f in files:
            entry = cached_files.get(f["path"])
            if entry and entry.get("size") == f["size"] and abs((entry.get("mtime") or 0) - f["mtime"]) < 0.001:
                f["cached_result"] = entry.get("result")
                cached_count += 1

        self._json(200, {
            "root": root_str,
            "files": files,
            "total": len(files),
            "cached_count": cached_count,
        })

    def _handle_cache_save(self):
        body = self._read_json_body()
        root = self._require_root(body.get("root", ""))
        root_str = str(root)
        entries = body.get("entries") or []
        saved = 0
        with CACHE_LOCK:
            cache = read_cache_unlocked()
            remember_root(cache, root_str)
            files = cache.setdefault("roots", {}).setdefault(root_str, {"files": {}})["files"]
            for e in entries:
                try:
                    p = self._authorize_path(e.get("path", ""), root)
                except Exception:
                    continue
                if p.exists():
                    st = p.stat()
                    size = e.get("size", st.st_size)
                    mtime = e.get("mtime", st.st_mtime)
                else:
                    size = e.get("size")
                    mtime = e.get("mtime")
                files[str(p)] = {
                    "size": size,
                    "mtime": mtime,
                    "result": e.get("result"),
                    "updated_at": now_iso(),
                }
                saved += 1
            cache["roots"][root_str]["updated_at"] = now_iso()
            write_json_atomic(CACHE_FILE, cache)
        self._json(200, {"ok": True, "saved": saved})

    # ---- media / frames ----
    def _handle_frames(self):
        body = self._read_json_body()
        root = self._require_root(body.get("root", ""))
        path = self._authorize_path(body.get("path", ""), root)
        if not path.exists() or not path.is_file():
            raise FileNotFoundError(f"文件不存在: {path}")
        max_width = int(body.get("maxWidth") or 512)
        count = int(body.get("count") or 1)
        cache_dir, meta = ensure_preview_frames(path, max_width, count)
        frames = frames_as_data_urls(cache_dir, meta)
        self._json(200, {
            "path": str(path),
            "type": meta.get("type"),
            "duration": meta.get("duration"),
            "frames": frames,
            "cached": True,
        })

    def _handle_thumb(self):
        q = self._query()
        root = self._require_root(q.get("root", ""))
        path = self._authorize_path(q.get("path", ""), root)
        if not path.exists():
            raise FileNotFoundError(f"文件不存在: {path}")
        max_width = int(q.get("maxWidth") or 512)
        cache_dir, meta = ensure_preview_frames(path, max_width, 1)
        frame_path = cache_dir / "0.jpg"
        if not frame_path.exists():
            raise FileNotFoundError("预览不存在")
        data = frame_path.read_bytes()
        self._send(200, data, "image/jpeg", {"Cache-Control": "private, max-age=3600"})

    def _handle_media(self):
        q = self._query()
        root = self._require_root(q.get("root", ""))
        path = self._authorize_path(q.get("path", ""), root)
        if not path.exists() or not path.is_file():
            raise FileNotFoundError(f"文件不存在: {path}")
        self._serve_file(path)

    def _serve_file(self, path: Path):
        size = path.stat().st_size
        ctype = mimetypes.guess_type(str(path))[0] or "application/octet-stream"
        range_header = self.headers.get("Range")
        start, end = 0, size - 1
        status = 200
        if range_header and range_header.startswith("bytes="):
            m = re.match(r"bytes=(\d*)-(\d*)", range_header)
            if m:
                s_raw, e_raw = m.groups()
                if s_raw:
                    start = int(s_raw)
                    end = int(e_raw) if e_raw else size - 1
                elif e_raw:
                    length = int(e_raw)
                    start = max(0, size - length)
                    end = size - 1
                if start >= size or start > end:
                    self._send(416, b"", ctype)
                    return
                end = min(end, size - 1)
                status = 206
        length = max(0, end - start + 1)
        self.send_response(status)
        self.send_header("Content-Type", ctype)
        self.send_header("Content-Length", str(length))
        self.send_header("Accept-Ranges", "bytes")
        if status == 206:
            self.send_header("Content-Range", f"bytes {start}-{end}/{size}")
        self._cors_headers()
        self.send_header("Connection", "close")
        self.end_headers()
        self.close_connection = True
        if self.command == "HEAD" or length == 0:
            return
        try:
            with path.open("rb") as fh:
                fh.seek(start)
                remaining = length
                while remaining > 0:
                    chunk = fh.read(min(256 * 1024, remaining))
                    if not chunk:
                        break
                    self.wfile.write(chunk)
                    remaining -= len(chunk)
        except (BrokenPipeError, ConnectionResetError):
            pass

    # ---- cleanup / trash ----
    def _handle_trash(self):
        body = self._read_json_body()
        root = self._require_root(body.get("root", ""))
        root_str = str(root)
        files = body.get("files") or []
        dry_run = bool(body.get("dry_run"))
        batch_name = str(body.get("batch_name") or "").strip()
        if batch_name and not re.match(r"^[0-9A-Za-z_-]{1,80}$", batch_name):
            self._error(400, "batch_name 只能包含字母、数字、下划线和短横线")
            return
        if not batch_name:
            batch_name = datetime.now().strftime("%Y%m%d-%H%M%S") + "-" + uuid.uuid4().hex[:4]

        trash_root = trash_root_for(root)
        batch_dir = trash_root / batch_name
        manifest = read_manifest(batch_dir) if batch_dir.exists() else None
        if manifest is None:
            manifest = {"batch_id": batch_name, "root": root_str, "created_at": now_iso(), "entries": []}

        results = []
        moved_paths = []
        for item in files:
            raw_path = item.get("path", "")
            try:
                src = self._authorize_path(raw_path, root)
                if not src.exists() or not src.is_file():
                    raise FileNotFoundError("文件不存在")
                rel = src.relative_to(root)
                size = src.stat().st_size
                dest = unique_path(batch_dir / rel)
                if dry_run:
                    results.append({
                        "ok": True,
                        "dry_run": True,
                        "path": str(src),
                        "rel_path": str(rel),
                        "planned_trash_path": str(dest),
                        "size": size,
                    })
                    continue
                dest.parent.mkdir(parents=True, exist_ok=True)
                shutil.move(str(src), str(dest))
                entry = {
                    "id": uuid.uuid4().hex,
                    "original_path": str(src),
                    "rel_path": str(rel),
                    "trash_path": str(dest),
                    "size": size,
                    "reason": item.get("reason") or "",
                    "match_score": item.get("match_score"),
                    "status": "active",
                    "trashed_at": now_iso(),
                }
                manifest["entries"].append(entry)
                write_manifest(batch_dir, manifest)
                moved_paths.append(str(src))
                results.append({
                    "ok": True,
                    "path": str(src),
                    "rel_path": str(rel),
                    "trash_path": str(dest),
                    "batch_id": batch_name,
                    "size": size,
                })
            except Exception as exc:
                results.append({"ok": False, "path": raw_path, "error": str(exc)})

        if moved_paths:
            remove_cache_entries(root_str, moved_paths)
        self._json(200, {
            "ok": True,
            "dry_run": dry_run,
            "batch_id": batch_name,
            "batch_dir": str(batch_dir),
            "results": results,
        })

    def _handle_trash_list(self):
        q = self._query()
        root = self._require_root(q.get("root", ""))
        trash_root = trash_root_for(root)
        entries = []
        if trash_root.exists():
            for batch_dir in sorted([d for d in trash_root.iterdir() if d.is_dir()], reverse=True):
                manifest = read_manifest(batch_dir)
                if not manifest:
                    continue
                for entry in manifest.get("entries", []):
                    if entry.get("status", "active") != "active":
                        continue
                    tp = Path(entry.get("trash_path", ""))
                    entries.append({
                        "batch_id": manifest.get("batch_id", batch_dir.name),
                        "original_path": entry.get("original_path"),
                        "rel_path": entry.get("rel_path"),
                        "trash_path": entry.get("trash_path"),
                        "size": entry.get("size", 0),
                        "reason": entry.get("reason", ""),
                        "match_score": entry.get("match_score"),
                        "trashed_at": entry.get("trashed_at"),
                        "exists": tp.exists(),
                    })
        entries.sort(key=lambda e: e.get("trashed_at") or "", reverse=True)
        self._json(200, {"root": str(root), "entries": entries, "total_size": sum(e.get("size", 0) for e in entries)})

    def _find_manifest_entry(self, body):
        root = self._require_root(body.get("root", ""))
        entry = body.get("entry") or {}
        batch_id = str(entry.get("batch_id") or "").strip()
        if not re.match(r"^[0-9A-Za-z_-]{1,80}$", batch_id):
            raise ValueError("无效的 batch_id")
        trash_root = trash_root_for(root)
        batch_dir = trash_root / batch_id
        manifest = read_manifest(batch_dir)
        if not manifest:
            raise FileNotFoundError("隔离批次不存在")
        target = None
        for e in manifest.get("entries", []):
            if e.get("trash_path") == entry.get("trash_path"):
                target = e
                break
        if target is None:
            raise FileNotFoundError("隔离记录不存在")
        return root, batch_dir, manifest, target

    def _handle_restore(self):
        body = self._read_json_body()
        root, batch_dir, manifest, entry = self._find_manifest_entry(body)
        if entry.get("status", "active") != "active":
            self._json(200, {"ok": False, "error": "该记录已不在隔离区"})
            return
        trash_file = Path(entry.get("trash_path", ""))
        if not path_within(trash_file.resolve(), trash_root_for(root).resolve()):
            raise PermissionError("隔离路径无效")
        if not trash_file.exists():
            self._json(200, {"ok": False, "error": "隔离文件已不存在"})
            return
        original = Path(entry.get("original_path", ""))
        if not path_within(original.resolve(), root.resolve()):
            raise PermissionError("原路径不在根目录内")
        dest = unique_path(original)
        dest.parent.mkdir(parents=True, exist_ok=True)
        shutil.move(str(trash_file), str(dest))
        entry["status"] = "restored"
        entry["restored_to"] = str(dest)
        entry["restored_at"] = now_iso()
        write_manifest(batch_dir, manifest)
        clean_empty_trash_dirs(trash_root_for(root))
        self._json(200, {
            "ok": True,
            "restored_to": str(dest),
            "renamed": dest != original,
        })

    def _handle_purge(self):
        body = self._read_json_body()
        root, batch_dir, manifest, entry = self._find_manifest_entry(body)
        if entry.get("status", "active") != "active":
            self._json(200, {"ok": False, "error": "该记录已不在隔离区"})
            return
        trash_file = Path(entry.get("trash_path", ""))
        if not path_within(trash_file.resolve(), trash_root_for(root).resolve()):
            raise PermissionError("隔离路径无效")
        freed = 0
        if trash_file.exists():
            try:
                freed = trash_file.stat().st_size
                trash_file.unlink()
            except OSError as exc:
                self._json(200, {"ok": False, "error": str(exc)})
                return
        entry["status"] = "purged"
        entry["purged_at"] = now_iso()
        write_manifest(batch_dir, manifest)
        clean_empty_trash_dirs(trash_root_for(root))
        self._json(200, {"ok": True, "freed_bytes": freed})

    def _handle_duplicates(self):
        body = self._read_json_body()
        root = self._require_root(body.get("root", ""))
        exclude_dirs = body.get("exclude_dirs") or []
        if isinstance(exclude_dirs, str):
            exclude_dirs = re.split(r"[,，\n]+", exclude_dirs)
        files = scan_media(root, exclude_dirs)
        by_size = {}
        for f in files:
            by_size.setdefault(f["size"], []).append(f)
        groups = []
        max_files = int(body.get("max_files") or 2000)
        checked = 0
        for size, group in by_size.items():
            if size <= 0 or len(group) < 2:
                continue
            by_hash = {}
            for f in group:
                if checked >= max_files:
                    break
                checked += 1
                p = Path(f["path"])
                h = hashlib.sha1()
                try:
                    with p.open("rb") as fh:
                        while True:
                            chunk = fh.read(1024 * 1024)
                            if not chunk:
                                break
                            h.update(chunk)
                except OSError:
                    continue
                digest = h.hexdigest()
                by_hash.setdefault(digest, []).append(f)
            for digest, dupes in by_hash.items():
                if len(dupes) > 1:
                    groups.append({"size": size, "hash": digest, "files": dupes})
        self._json(200, {"root": str(root), "groups": groups, "checked": checked, "truncated": checked >= max_files})


def main():
    parser = argparse.ArgumentParser(description="Local Decision Studio server + magpie proxy")
    parser.add_argument("--host", default="127.0.0.1")
    parser.add_argument("--port", type=int, default=8787)
    parser.add_argument("--magpie", default=os.environ.get("MAGPIE_BASE_URL", "http://127.0.0.1:3425"))
    parser.add_argument("--token", default=os.environ.get("MAGPIE_TOKEN", "magpie"),
                        help="Default Authorization bearer used when the browser does not send one")
    args = parser.parse_args()

    server = LocalServer((args.host, args.port), Handler)
    server.magpie_base = args.magpie.rstrip("/")
    server.token = args.token
    server.allowed_roots = set()
    server.allowed_roots_lock = threading.Lock()
    print(f"Local Decision Studio: http://{args.host}:{args.port}/")
    print(f"Generator proxy:       http://{args.host}:{args.port}/proxy/v1/chat/completions -> {server.magpie_base}/v1/chat/completions")
    print("Press Ctrl+C to stop.")
    try:
        server.serve_forever()
    except KeyboardInterrupt:
        pass
    finally:
        server.server_close()


if __name__ == "__main__":
    main()
