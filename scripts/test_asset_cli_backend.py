"""Compatibility tests for the optional native asset CLI backend."""
from __future__ import annotations

from concurrent.futures import ThreadPoolExecutor
import hashlib
import importlib
import os
from pathlib import Path
import subprocess
import sys

import pytest

import asset_cli_backend as backend


ROOT = Path(__file__).resolve().parents[1]
CLI_ROOT = ROOT / "tools" / "mltd-asset-cli"


@pytest.fixture(scope="session")
def native_cli(tmp_path_factory: pytest.TempPathFactory) -> str:
    provided = os.environ.get("MLTD_ASSET_CLI", "").strip()
    if provided:
        binary = Path(provided).expanduser().resolve()
        assert binary.is_file(), "MLTD_ASSET_CLI must name the provided CLI binary"
        return str(binary)

    output = tmp_path_factory.mktemp("asset-cli") / (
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
def clean_backend() -> None:
    backend.close()
    yield
    backend.close()


def digest(body: bytes) -> str:
    return hashlib.sha256(body).hexdigest()


def test_auto_mode_selects_native_binary_without_python_fallback(
    native_cli: str,
    monkeypatch: pytest.MonkeyPatch,
    tmp_path: Path,
) -> None:
    monkeypatch.setenv("MLTD_ASSET_BACKEND", "auto")
    monkeypatch.setenv("MLTD_ASSET_CLI", native_cli)
    source = tmp_path / "native-object.bin"
    source.write_bytes(b"native selection")
    expected = digest(source.read_bytes())
    spawned = []
    real_popen = backend.subprocess.Popen

    def tracked_popen(*args, **kwargs):
        process = real_popen(*args, **kwargs)
        spawned.append(process)
        return process

    monkeypatch.setattr(backend.subprocess, "Popen", tracked_popen)
    monkeypatch.setattr(
        backend,
        "_python_sha256_file",
        lambda *_args, **_kwargs: pytest.fail("Python fallback was used in auto native mode"),
    )

    assert backend.enabled() is True
    assert backend.sha256_file(source) == expected
    assert len(spawned) == 1
    assert backend._process is spawned[0]
    assert spawned[0].poll() is None


def test_auto_mode_without_native_binary_uses_python_fallback(
    monkeypatch: pytest.MonkeyPatch,
    tmp_path: Path,
) -> None:
    monkeypatch.setenv("MLTD_ASSET_BACKEND", "auto")
    monkeypatch.delenv("MLTD_ASSET_CLI", raising=False)
    monkeypatch.setattr(backend, "_ROOT", tmp_path)
    monkeypatch.setattr(backend.shutil, "which", lambda _name: None)
    source = tmp_path / "python-object.bin"
    source.write_bytes(b"python fallback")

    assert backend.enabled() is False
    assert backend.call("hash-files", paths=[str(source)], workers=1) is None
    assert backend.sha256_file(source) == digest(source.read_bytes())
    assert backend._process is None


def test_explicit_go_missing_binary_fails_closed(
    monkeypatch: pytest.MonkeyPatch,
    tmp_path: Path,
) -> None:
    missing = tmp_path / "missing-mltd-asset-cli.exe"
    monkeypatch.setenv("MLTD_ASSET_BACKEND", "go")
    monkeypatch.setenv("MLTD_ASSET_CLI", str(missing))

    with pytest.raises(backend.NativeError, match="does not name an existing binary"):
        backend.enabled()
    assert backend._process is None


def test_selected_native_operation_error_is_not_retried_in_python(
    native_cli: str,
    monkeypatch: pytest.MonkeyPatch,
    tmp_path: Path,
) -> None:
    monkeypatch.setenv("MLTD_ASSET_BACKEND", "go")
    monkeypatch.setenv("MLTD_ASSET_CLI", native_cli)
    missing = tmp_path / "missing.bin"
    valid = tmp_path / "valid.bin"
    valid.write_bytes(b"valid after native error")
    spawned = []
    real_popen = backend.subprocess.Popen

    def tracked_popen(*args, **kwargs):
        process = real_popen(*args, **kwargs)
        spawned.append(process)
        return process

    monkeypatch.setattr(backend.subprocess, "Popen", tracked_popen)

    with pytest.raises(backend.NativeError) as failure:
        backend.call("hash-files", paths=[str(missing)], workers=1)
    assert failure.value.kind == "not_found"
    assert len(spawned) == 1

    result = backend.call("hash-files", paths=[str(valid)], workers=1)
    assert result == [
        {
            "path": str(valid),
            "sha256": digest(valid.read_bytes()),
            "size": valid.stat().st_size,
        }
    ]
    assert len(spawned) == 1
    assert spawned[0].poll() is None


def test_import_aliases_share_one_persistent_correlated_process(
    native_cli: str,
    monkeypatch: pytest.MonkeyPatch,
    tmp_path: Path,
) -> None:
    monkeypatch.setenv("MLTD_ASSET_BACKEND", "go")
    monkeypatch.setenv("MLTD_ASSET_CLI", native_cli)
    direct = importlib.import_module("asset_cli_backend")
    namespaced = importlib.import_module("scripts.asset_cli_backend")
    assert direct is backend
    assert namespaced is backend
    assert direct._lock is namespaced._lock

    sources = []
    for index in range(8):
        source = tmp_path / f"concurrent-{index}.bin"
        source.write_bytes(f"object-{index}".encode("ascii"))
        sources.append(source)

    spawned = []
    real_popen = backend.subprocess.Popen

    def tracked_popen(*args, **kwargs):
        process = real_popen(*args, **kwargs)
        spawned.append(process)
        return process

    monkeypatch.setattr(backend.subprocess, "Popen", tracked_popen)

    def hash_one(index: int) -> dict:
        module = direct if index % 2 == 0 else namespaced
        return module.call(
            "hash-files",
            paths=[str(sources[index])],
            workers=1,
        )[0]

    with ThreadPoolExecutor(max_workers=4) as pool:
        results = list(pool.map(hash_one, range(len(sources))))

    assert [row["path"] for row in results] == [str(path) for path in sources]
    assert [row["sha256"] for row in results] == [
        digest(path.read_bytes()) for path in sources
    ]
    assert len(spawned) == 1
    process = spawned[0]
    assert backend._process is process
    assert process.poll() is None

    direct.close()
    assert process.poll() is not None
    assert process.stdin is not None and process.stdin.closed
    assert process.stdout is not None and process.stdout.closed
    assert process.stderr is not None and process.stderr.closed
    assert backend._process is None


def test_one_shot_calls_do_not_retain_the_persistent_process(
    native_cli: str,
    monkeypatch: pytest.MonkeyPatch,
    tmp_path: Path,
) -> None:
    monkeypatch.setenv("MLTD_ASSET_BACKEND", "go")
    monkeypatch.setenv("MLTD_ASSET_CLI", native_cli)
    sources = [tmp_path / "first.bin", tmp_path / "second.bin"]
    sources[0].write_bytes(b"first one-shot")
    sources[1].write_bytes(b"second one-shot")
    spawned = []
    real_popen = backend.subprocess.Popen

    def tracked_popen(*args, **kwargs):
        process = real_popen(*args, **kwargs)
        spawned.append(process)
        return process

    monkeypatch.setattr(backend.subprocess, "Popen", tracked_popen)
    direct = importlib.import_module("asset_cli_backend")
    namespaced = importlib.import_module("scripts.asset_cli_backend")

    for module, source in zip((direct, namespaced), sources):
        rows = module.call(
            "hash-files",
            persistent=False,
            paths=[str(source)],
            workers=1,
        )
        assert rows[0]["sha256"] == digest(source.read_bytes())
        assert backend._process is None

    assert len(spawned) == 2
    assert all(process.poll() is not None for process in spawned)


@pytest.mark.parametrize("mode", ["python", "go"])
def test_corrupt_legacy_cas_is_rejected_before_flat_publication(
    mode: str, native_cli: str, monkeypatch: pytest.MonkeyPatch, tmp_path: Path,
) -> None:
    from scripts import assets_generated_index as store_module

    monkeypatch.setenv("MLTD_ASSET_BACKEND", mode)
    monkeypatch.setenv("MLTD_ASSET_CLI", native_cli)
    source = tmp_path / "source.bin"
    source.write_bytes(b"legitimate artifact")
    expected = digest(source.read_bytes())
    store = store_module.GeneratedStore(tmp_path / "store")
    legacy = store.legacy_object_path(expected)
    legacy.parent.mkdir(parents=True)
    legacy.write_bytes(b"corrupt legacy content")
    before = legacy.read_bytes()
    with pytest.raises(store_module.GeneratedStoreError, match="refusing to adopt"):
        store.put_object(source)
    assert legacy.read_bytes() == before
    assert not store.object_path(expected).exists()


@pytest.mark.parametrize("envelope", [b'{"ok":true}\n', b'{"ok":true,"result":null}\n'])
def test_selected_native_success_must_have_a_result(envelope: bytes) -> None:
    with pytest.raises(backend.NativeError, match="returned no result") as error:
        backend._response(envelope)
    assert error.value.kind == "transport"
