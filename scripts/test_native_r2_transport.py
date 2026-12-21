"""Process and HTTP integration tests for the native R2 compatibility transport."""
from __future__ import annotations

from concurrent.futures import ThreadPoolExecutor
from dataclasses import dataclass
import hashlib
import io
import json
import os
from pathlib import Path
from contextlib import nullcontext
from types import SimpleNamespace
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
import subprocess
import threading
import time
import urllib.parse

import pytest

import asset_cli_backend as backend
import r2_release_storage as tool


ROOT = Path(__file__).resolve().parents[1]
CLI_ROOT = ROOT / "tools" / "mltd-asset-cli"
FIXTURE_TOKEN = "-".join(("fixture", "only", "r2", "token", "not", "real"))


@pytest.mark.parametrize("mode", ["trailing", "second-corrupt"])
def test_python_batch_checks_complete_frame_before_replacing_any_target(tmp_path, monkeypatch, mode):
    bodies = [b"first-valid-object", b"second-valid-object"]
    items = [(digest(body), len(body), tmp_path / f"object-{i}") for i, body in enumerate(bodies)]
    for _, _, target in items:
        target.write_bytes(b"previous")
    header = json.dumps([{"key": "objects/sha256/" + d, "size": size}
                         for d, size, _ in items]).encode()
    payload = bodies[0] + (b"wrong-second-bytes" if mode == "second-corrupt" else bodies[1])
    frame = len(header).to_bytes(4, "big") + header + payload + (b"!" if mode == "trailing" else b"")
    transport = object.__new__(tool.Transport)
    transport.url, transport.token = "https://publisher.example.invalid", "fixture-only"
    transport.session = lambda: SimpleNamespace(post=lambda *args, **kwargs:
        nullcontext(SimpleNamespace(status_code=200, raw=io.BytesIO(frame))))
    monkeypatch.setattr(tool, "time", SimpleNamespace(sleep=lambda _: None))
    with pytest.raises((ValueError, RuntimeError)):
        transport.download_batch(items)
    assert [target.read_bytes() for _, _, target in items] == [b"previous", b"previous"]
    assert list(tmp_path.glob(".r2-batch-*.tmp")) == []


@pytest.mark.parametrize("invalid", ["../../outside", "", 100, "１２３"])
def test_references_rejects_invalid_retained_version_before_read(tmp_path, invalid):
    with pytest.raises(ValueError, match="Invalid retained release version"):
        tool.references(tmp_path, [invalid])


@dataclass(frozen=True)
class RecordedRequest:
    method: str
    path: str
    headers: dict[str, str]
    body: bytes


class PublisherServer:
    def __init__(self, responder):
        self.responder = responder
        self.requests: list[RecordedRequest] = []
        self._lock = threading.Lock()
        self.active = 0
        self.max_active = 0
        owner = self

        class Handler(BaseHTTPRequestHandler):
            protocol_version = "HTTP/1.1"

            def do_GET(self) -> None:
                owner._handle(self)

            def do_PUT(self) -> None:
                owner._handle(self)

            def do_POST(self) -> None:
                owner._handle(self)

            def log_message(self, _format: str, *_args) -> None:
                return

        self._server = ThreadingHTTPServer(("127.0.0.1", 0), Handler)
        self._server.daemon_threads = True
        self._thread = threading.Thread(
            target=self._server.serve_forever,
            name="r2-publisher-fixture",
            daemon=True,
        )
        self._thread.start()

    @property
    def url(self) -> str:
        host, port = self._server.server_address
        return f"http://{host}:{port}"

    def close(self) -> None:
        self._server.shutdown()
        self._server.server_close()
        self._thread.join(timeout=5)

    def _handle(self, handler: BaseHTTPRequestHandler) -> None:
        length = int(handler.headers.get("Content-Length", "0") or 0)
        body = handler.rfile.read(length) if length else b""
        request = RecordedRequest(
            handler.command,
            handler.path,
            {key.lower(): value for key, value in handler.headers.items()},
            body,
        )
        with self._lock:
            self.requests.append(request)
            self.active += 1
            self.max_active = max(self.max_active, self.active)
        try:
            status, headers, response = self.responder(request)
            handler.send_response(status)
            for key, value in headers.items():
                handler.send_header(key, value)
            handler.send_header("Content-Length", str(len(response)))
            handler.send_header("Connection", "close")
            handler.end_headers()
            if response:
                handler.wfile.write(response)
        finally:
            with self._lock:
                self.active -= 1


@pytest.fixture(scope="session")
def native_cli(tmp_path_factory: pytest.TempPathFactory) -> str:
    provided = os.environ.get("MLTD_ASSET_CLI", "").strip()
    if provided:
        binary = Path(provided).expanduser().resolve()
        assert binary.is_file(), "MLTD_ASSET_CLI must name the provided CLI binary"
        return str(binary)

    output = tmp_path_factory.mktemp("native-r2-cli") / (
        "mltd-asset-cli.exe" if os.name == "nt" else "mltd-asset-cli"
    )
    completed = subprocess.run(
        ["go", "build", "-o", str(output), "./cmd/mltd-asset-cli"],
        cwd=CLI_ROOT,
        capture_output=True,
        text=True,
        check=False,
    )
    assert completed.returncode == 0, completed.stderr
    return str(output)


@pytest.fixture(autouse=True)
def native_backend(native_cli: str, monkeypatch: pytest.MonkeyPatch) -> None:
    backend.close()
    monkeypatch.setenv("MLTD_ASSET_BACKEND", "go")
    monkeypatch.setenv("MLTD_ASSET_CLI", native_cli)
    monkeypatch.delenv("R2_CI_CLASS_B_LIMIT", raising=False)
    yield
    backend.close()


def digest(body: bytes) -> str:
    return hashlib.sha256(body).hexdigest()


def make_transport(
    tmp_path: Path,
    monkeypatch: pytest.MonkeyPatch,
    url: str,
    *,
    class_b_limit: int | None = None,
) -> tool.NativeTransport:
    config = tmp_path / "configs"
    config.mkdir()
    (config / "r2-storage.json").write_text(
        json.dumps({"publisher_url": url}),
        encoding="utf-8",
    )
    monkeypatch.setenv("R2_PUBLISH_TOKEN", FIXTURE_TOKEN)
    if class_b_limit is None:
        monkeypatch.delenv("R2_CI_CLASS_B_LIMIT", raising=False)
    else:
        monkeypatch.setenv("R2_CI_CLASS_B_LIMIT", str(class_b_limit))
    return tool.NativeTransport(tmp_path)


def track_native_calls(monkeypatch: pytest.MonkeyPatch) -> list[tuple[str, bool]]:
    calls: list[tuple[str, bool]] = []
    original = tool._native_call

    def tracked(command: str, *args, **kwargs):
        calls.append((command, kwargs.get("persistent")))
        return original(command, *args, **kwargs)

    monkeypatch.setattr(tool, "_native_call", tracked)
    return calls


def test_native_transport_streams_inventory_put_get_and_verified_fetch(
    tmp_path: Path,
    monkeypatch: pytest.MonkeyPatch,
) -> None:
    body = b"native-r2-object"
    object_digest = digest(body)
    key = "objects/sha256/" + object_digest

    def respond(request: RecordedRequest):
        parsed = urllib.parse.urlsplit(request.path)
        if request.method == "GET" and parsed.path == "/inventory":
            assert urllib.parse.parse_qs(parsed.query) == {
                "prefix": ["objects/sha256/"]
            }
            return (
                200,
                {"Content-Type": "application/json"},
                json.dumps(
                    {
                        "objects": [
                            {
                                "key": key,
                                "sha256": object_digest,
                                "size": len(body),
                            }
                        ],
                        "cursor": None,
                    }
                ).encode("utf-8"),
            )
        if request.method == "PUT":
            assert request.path == "/" + key
            assert request.body == body
            return (
                200,
                {"Content-Type": "application/json"},
                json.dumps({"sha256": object_digest, "size": len(body)}).encode(
                    "utf-8"
                ),
            )
        if request.method == "GET":
            assert request.path == "/" + key
            return 200, {"Content-Type": "application/octet-stream"}, body
        raise AssertionError("unexpected fixture request")

    server = PublisherServer(respond)
    try:
        transport = make_transport(tmp_path, monkeypatch, server.url)
        calls = track_native_calls(monkeypatch)
        assert transport.inventory("objects/sha256/") == {key: len(body)}
        source = tmp_path / "source.bin"
        source.write_bytes(body)
        assert tool.upload(transport, key, source, {}) == (
            object_digest,
            len(body),
        )
        target = tmp_path / "downloaded.bin"
        tool.fetch(transport, key, target)
        assert target.read_bytes() == body
        assert calls == [
            ("r2-request", False),
            ("r2-request", False),
            ("r2-request", False),
        ]
        assert [request.headers.get("authorization") for request in server.requests] == [
            "Bearer " + FIXTURE_TOKEN
        ] * 3
        assert server.requests[1].headers["content-length"] == str(len(body))
        assert server.requests[1].headers["content-type"] == "application/octet-stream"
        assert server.requests[2].headers["accept-encoding"] == "identity"
        assert transport.usage["class_a_list"] == 1
        assert transport.usage["class_a_put"] == 1
        assert transport.usage["class_b_get"] == 1
    finally:
        server.close()


def test_native_transport_corrupt_download_preserves_previous_target(
    tmp_path: Path,
    monkeypatch: pytest.MonkeyPatch,
) -> None:
    expected = b"expected-native-object"
    object_digest = digest(expected)
    key = "objects/sha256/" + object_digest
    target = tmp_path / "downloads" / "target.bin"
    target.parent.mkdir()
    target.write_bytes(b"previous-good-target")
    previous = target.read_bytes()

    def respond(request: RecordedRequest):
        return 200, {"Content-Type": "application/octet-stream"}, b"corrupt!"

    server = PublisherServer(respond)
    try:
        transport = make_transport(tmp_path, monkeypatch, server.url)
        with pytest.raises(ValueError, match="wrong checksum"):
            tool.fetch(transport, key, target)
        assert target.read_bytes() == previous
        assert not target.with_name(target.name + ".tmp").exists()
        assert list(target.parent.glob(".r2-*.tmp")) == []
    finally:
        server.close()


def test_native_transport_batch_uses_exact_order_metadata_and_payload(
    tmp_path: Path,
    monkeypatch: pytest.MonkeyPatch,
) -> None:
    bodies = [b"alpha-object", b"bravo-object!"]
    items = [
        (digest(body), len(body), tmp_path / "downloads" / f"object-{index}.bin")
        for index, body in enumerate(bodies)
    ]
    keys = ["objects/sha256/" + item[0] for item in items]
    metadata = [
        {"key": key, "size": item[1]} for key, item in zip(keys, items)
    ]
    header = json.dumps(metadata, separators=(",", ":")).encode("utf-8")
    frame = len(header).to_bytes(4, "big") + header + b"".join(bodies)

    def respond(request: RecordedRequest):
        assert request.method == "POST"
        assert request.path == "/batch"
        assert json.loads(request.body) == keys
        return 200, {"Content-Type": "application/octet-stream"}, frame

    server = PublisherServer(respond)
    try:
        transport = make_transport(tmp_path, monkeypatch, server.url)
        calls = track_native_calls(monkeypatch)
        transport.download_batch(items)
        assert [item[2].read_bytes() for item in items] == bodies
        assert calls == [("r2-batch", False)]
        assert transport.usage["class_b_get"] == 2
        assert transport.usage["batch_http"] == 1
        assert len(server.requests) == 1
        assert server.requests[0].headers.get("authorization") == (
            "Bearer " + FIXTURE_TOKEN
        )
        assert server.requests[0].headers.get("accept-encoding") == "identity"
    finally:
        server.close()


@pytest.mark.parametrize("mode", ["wrong-metadata", "oversized-header", "trailing-byte"])
def test_native_transport_batch_rejects_invalid_framing_before_install(
    tmp_path: Path,
    monkeypatch: pytest.MonkeyPatch,
    mode: str,
) -> None:
    bodies = [b"first-batch-object", b"second-batch-object"]
    items = [
        (digest(body), len(body), tmp_path / "downloads" / f"{index}.bin")
        for index, body in enumerate(bodies)
    ]
    for _, _, target in items:
        target.parent.mkdir(exist_ok=True)
        target.write_bytes(b"previous-" + target.name.encode("ascii"))
    previous = {target: target.read_bytes() for _, _, target in items}
    keys = ["objects/sha256/" + item[0] for item in items]
    metadata = [{"key": key, "size": item[1]} for key, item in zip(keys, items)]
    if mode == "wrong-metadata":
        metadata.reverse()
    header = json.dumps(metadata, separators=(",", ":")).encode("utf-8")
    payload = b"".join(bodies)
    if mode == "oversized-header":
        frame = (32769).to_bytes(4, "big") + header + payload
    else:
        frame = len(header).to_bytes(4, "big") + header + payload
        if mode == "trailing-byte":
            frame += b"!"

    def respond(_request: RecordedRequest):
        return 200, {"Content-Type": "application/octet-stream"}, frame

    server = PublisherServer(respond)
    try:
        transport = make_transport(tmp_path, monkeypatch, server.url)
        monkeypatch.setattr(tool, "time", SimpleNamespace(sleep=lambda _seconds: None))
        with pytest.raises(ValueError):
            transport.download_batch(items)
        assert {target: target.read_bytes() for target in previous} == previous
        assert list((tmp_path / "downloads").glob(".r2-*.tmp")) == []
        assert len(server.requests) == 1
    finally:
        server.close()


def test_native_transport_class_b_budget_is_checked_before_native_or_http(
    tmp_path: Path,
    monkeypatch: pytest.MonkeyPatch,
) -> None:
    server = PublisherServer(
        lambda _request: (500, {"Content-Type": "text/plain"}, b"must not run")
    )
    try:
        transport = make_transport(
            tmp_path,
            monkeypatch,
            server.url,
            class_b_limit=1,
        )
        monkeypatch.setattr(
            tool,
            "_native_call",
            lambda *_args, **_kwargs: pytest.fail(
                "native backend ran before the Class B budget gate"
            ),
        )
        rows = [
            (digest(body), len(body), tmp_path / "downloads" / str(index))
            for index, body in enumerate((b"a", b"b"))
        ]
        with pytest.raises(RuntimeError, match="Class B budget exceeded"):
            transport.download_batch(rows)
        assert server.requests == []
        assert transport.usage["class_b_get"] == 0
        assert transport.usage["batch_http"] == 0
    finally:
        server.close()


def test_native_transport_transient_retry_uses_python_sleep_and_one_shot_processes(
    tmp_path: Path,
    monkeypatch: pytest.MonkeyPatch,
) -> None:
    body = b"successful-after-retry"
    object_digest = digest(body)
    key = "objects/sha256/" + object_digest
    attempts = 0

    def respond(_request: RecordedRequest):
        nonlocal attempts
        attempts += 1
        if attempts == 1:
            return 503, {"Content-Type": "text/plain"}, b"temporary"
        return 200, {"Content-Type": "application/octet-stream"}, body

    server = PublisherServer(respond)
    try:
        transport = make_transport(tmp_path, monkeypatch, server.url)
        calls = track_native_calls(monkeypatch)
        sleeps: list[int] = []
        # Keep subprocess's POSIX timeout polling on the real stdlib clock.
        monkeypatch.setattr(tool, "time", SimpleNamespace(sleep=sleeps.append))
        target = tmp_path / "retry.bin"
        assert transport.request(key, path=target) is None
        assert target.read_bytes() == body
        assert attempts == 2
        assert calls == [("r2-request", False), ("r2-request", False)]
        assert sleeps == [1]
        assert transport.usage["class_b_get"] == 2
    finally:
        server.close()


def test_native_transport_redirect_is_not_followed_or_credentialed(
    tmp_path: Path,
    monkeypatch: pytest.MonkeyPatch,
) -> None:
    captured = PublisherServer(
        lambda _request: pytest.fail("redirect destination must not be called")
    )
    redirects = PublisherServer(
        lambda _request: (
            302,
            {"Location": captured.url + "/captured"},
            b"",
        )
    )
    try:
        transport = make_transport(tmp_path, monkeypatch, redirects.url)
        key = "objects/sha256/" + digest(b"redirected-object")
        with pytest.raises(ValueError) as failure:
            transport.request(key, path=tmp_path / "redirect.bin")
        assert captured.requests == []
        assert len(redirects.requests) == 1
        assert redirects.requests[0].headers.get("authorization") == (
            "Bearer " + FIXTURE_TOKEN
        )
        assert FIXTURE_TOKEN not in str(failure.value)
        assert FIXTURE_TOKEN not in repr(failure.value)
    finally:
        redirects.close()
        captured.close()


def test_native_transport_one_shot_processes_allow_bounded_parallel_gets(
    tmp_path: Path,
    monkeypatch: pytest.MonkeyPatch,
) -> None:
    gate = threading.Event()
    bodies = {
        "objects/sha256/" + digest(body): body
        for body in (b"parallel-a", b"parallel-b", b"parallel-c", b"parallel-d")
    }

    def respond(request: RecordedRequest):
        key = request.path.removeprefix("/")
        if server.max_active >= 2:
            gate.set()
        gate.wait(timeout=1.5)
        return 200, {"Content-Type": "application/octet-stream"}, bodies[key]

    server = PublisherServer(respond)
    try:
        transport = make_transport(tmp_path, monkeypatch, server.url)
        calls = track_native_calls(monkeypatch)
        targets = [tmp_path / "parallel" / str(index) for index in range(4)]

        def request_one(pair) -> None:
            key, target = pair
            transport.request(key, path=target)

        with ThreadPoolExecutor(max_workers=4) as pool:
            list(pool.map(request_one, zip(bodies, targets)))

        assert server.max_active >= 2
        assert [target.read_bytes() for target in targets] == list(bodies.values())
        assert calls == [("r2-request", False)] * 4
    finally:
        server.close()
