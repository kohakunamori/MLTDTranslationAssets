"""Optional native deterministic asset operations, with one owned process.

Auto mode uses an installed binary and otherwise preserves Python. Explicit Go
mode requires a binary. Once selected, native failures are reported and never
silently retried through a different implementation.
"""
from __future__ import annotations

import atexit
import json
import os
from pathlib import Path
import shutil
import subprocess
import sys
import threading

from pipelines.core.hashing import sha256_file as _python_sha256_file

# Existing consumers import scripts both as a namespace and directly from the
# scripts directory. Share the process and lock across those two import names.
sys.modules.setdefault("asset_cli_backend", sys.modules[__name__])
sys.modules.setdefault("scripts.asset_cli_backend", sys.modules[__name__])

_ROOT = Path(__file__).resolve().parents[1]
_MAX_LINE = 16 * 1024 * 1024
_lock = threading.RLock()
_process: subprocess.Popen | None = None
_signature: tuple | None = None


class NativeError(RuntimeError):
    def __init__(self, message: str, *, kind: str = "validation"):
        super().__init__(message)
        self.kind = kind


def _binary() -> str | None:
    mode = os.environ.get("MLTD_ASSET_BACKEND", "auto").strip().lower()
    if mode not in {"auto", "python", "go"}:
        raise NativeError("MLTD_ASSET_BACKEND must be auto, python or go")
    if mode == "python":
        return None
    explicit = os.environ.get("MLTD_ASSET_CLI", "").strip()
    executable = "mltd-asset-cli.exe" if os.name == "nt" else "mltd-asset-cli"
    if explicit:
        selected = Path(explicit).expanduser()
        if not selected.is_file():
            raise NativeError("MLTD_ASSET_CLI does not name an existing binary")
        return str(selected.resolve())
    local = _ROOT / "tools" / "mltd-asset-cli" / "bin" / executable
    if local.is_file():
        return str(local)
    found = shutil.which(executable)
    if found:
        return found
    if mode == "go":
        raise NativeError("Go backend requested but mltd-asset-cli is unavailable")
    return None


def enabled() -> bool:
    return _binary() is not None


def close() -> None:
    global _process, _signature
    with _lock:
        process, _process, _signature = _process, None, None
        if process is None:
            return
        if process.stdin is not None:
            process.stdin.close()
        try:
            process.wait(timeout=2)
        except subprocess.TimeoutExpired:
            process.terminate()
            try:
                process.wait(timeout=2)
            except subprocess.TimeoutExpired:
                process.kill()
                process.wait(timeout=2)
        if process.stdout is not None:
            process.stdout.close()
        if process.stderr is not None:
            process.stderr.close()


def _response(line: bytes):
    if not line.endswith(b"\n") or len(line) > _MAX_LINE:
        raise NativeError("selected native backend returned an invalid response", kind="transport")
    try:
        response = json.loads(line)
    except (ValueError, UnicodeError) as error:
        raise NativeError("selected native backend returned invalid JSON", kind="transport") from error
    if not isinstance(response, dict) or type(response.get("ok")) is not bool:
        raise NativeError("selected native backend returned an invalid envelope", kind="transport")
    if not response["ok"]:
        failure = response.get("error")
        if not isinstance(failure, dict) or not isinstance(failure.get("message"), str):
            raise NativeError("selected native backend returned an invalid error", kind="transport")
        raise NativeError(failure["message"], kind=failure.get("kind", "validation"))
    if "result" not in response or response["result"] is None:
        raise NativeError("selected native backend returned no result", kind="transport")
    return response["result"]


def call(command: str, *, persistent: bool = True, **arguments):
    global _process, _signature
    executable = _binary()
    if executable is None:
        return None
    request = json.dumps({"command": command, "arguments": arguments},
                         ensure_ascii=True, separators=(",", ":")).encode("utf-8") + b"\n"
    if len(request) > _MAX_LINE:
        raise NativeError("native request is too large")
    # Network calls already have a bounded ThreadPool in the publisher. A
    # separate owned process per in-flight call preserves that concurrency;
    # local hashes and validation reuse the inexpensive persistent process.
    if not persistent:
        try:
            result = subprocess.run([executable, command],
                                    input=json.dumps(arguments, ensure_ascii=True).encode("utf-8"),
                                    stdout=subprocess.PIPE, stderr=subprocess.PIPE, timeout=210,
                                    creationflags=subprocess.CREATE_NO_WINDOW if os.name == "nt" else 0)
        except (OSError, subprocess.TimeoutExpired) as error:
            raise NativeError("selected native backend execution failed", kind="transport") from error
        value = _response(result.stdout)
        if result.returncode != 0:
            raise NativeError("selected native backend exited unsuccessfully", kind="transport")
        return value
    with _lock:
        signature = (os.getpid(), executable)
        if _signature != signature:
            close()
            _process = subprocess.Popen([executable, "serve"], stdin=subprocess.PIPE,
                                        stdout=subprocess.PIPE, stderr=subprocess.PIPE,
                                        creationflags=subprocess.CREATE_NO_WINDOW if os.name == "nt" else 0)
            _signature = signature
        process = _process
        if process is None or process.poll() is not None:
            raise NativeError("selected native backend exited", kind="transport")
        try:
            process.stdin.write(request)
            process.stdin.flush()
            line = process.stdout.readline(_MAX_LINE + 1)
        except OSError as error:
            close()
            raise NativeError("selected native backend communication failed", kind="transport") from error
        try:
            return _response(line)
        except NativeError as error:
            if error.kind == "transport":
                close()
            raise


def sha256_file(path: Path, *, chunk_size: int = 1 << 20) -> str:
    result = call("hash-files", paths=[str(path)], workers=1)
    if result is not None:
        return result[0]["sha256"]
    return _python_sha256_file(Path(path), chunk_size=chunk_size)


def sha256_files(paths, *, workers: int = 8) -> list[dict]:
    paths = [str(path) for path in paths]
    result = call("hash-files", paths=paths, workers=workers)
    if result is not None:
        return result
    return [{"path": path, "sha256": sha256_file(Path(path)), "size": Path(path).stat().st_size}
            for path in paths]


atexit.register(close)
