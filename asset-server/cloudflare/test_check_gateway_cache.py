'''Gateway live acceptance must recognize pack hits as real cache savings.'''
import sys
from pathlib import Path
sys.path.insert(0, str(Path(__file__).resolve().parent))
import check_gateway


def test_packed_hit_stops_retry_without_extra_requests(monkeypatch):
    calls = []

    class Runner:
        def request(self, url):
            calls.append(url)
            return 200, {'x-mltd-cache': 'pack-miss' if len(calls) == 1 else 'pack-hit'}, b'bytes'

    monkeypatch.setattr(check_gateway.time, 'sleep', lambda _: None)
    status, headers, body, _ = check_gateway.read_until_cached(Runner(), 'https://example.test/asset')
    assert status == 200
    assert body == b'bytes'
    assert headers['x-mltd-cache'] == 'pack-hit'
    assert len(calls) == 2


def test_single_object_hit_still_accepted():
    class Runner:
        def request(self, url):
            return 200, {'x-mltd-cache': 'hit'}, b'bytes'

    _, headers, _, _ = check_gateway.read_until_cached(Runner(), 'https://example.test/asset')
    assert headers['x-mltd-cache'] == 'hit'


def test_pick_translated_loads_r2_inventory_at_most_once(tmp_path, monkeypatch):
    import json

    pool = tmp_path / 'generated' / 'objects' / 'sha256'
    pool.mkdir(parents=True)
    inv_path = tmp_path / 'generated' / 'r2-storage.json'
    entries = []
    objects = {}
    for i in range(50):
        digest = f'{i:064x}'
        entries.append({'artifact_sha256': digest, 'runtime_path': f'p/{i}.unity3d', 'logical_key': f'k{i}'})
        objects[digest] = 100 + i
    inv_path.write_text(json.dumps({'objects': objects}), encoding='utf-8')

    reads = 0
    orig_read_text = Path.read_text

    def counted_read_text(self, *args, **kwargs):
        nonlocal reads
        if self == inv_path:
            reads += 1
        return orig_read_text(self, *args, **kwargs)

    monkeypatch.setattr(Path, 'read_text', counted_read_text)
    chosen = check_gateway.pick_translated({'entries': entries}, pool, 3, 10000, 123)
    assert len(chosen) == 3
    assert reads == 1
