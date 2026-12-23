"""Production routing and failure propagation across reusable workflow jobs."""
from pathlib import Path
import re

import pytest
import yaml

from ci_pipeline import plan

ROOT = Path(__file__).resolve().parents[1]
FLOWS = ROOT / '.github/workflows'


def workflow(name):
    return yaml.safe_load((FLOWS / name).read_text(encoding='utf-8'))


def evaluate(expression, values):
    expression = re.sub(r'\b(?:needs|inputs)\.[\w.-]+', lambda m: repr(values.get(m[0], '')), expression)
    expression = expression.replace('always()', 'True').replace('cancelled()', 'False')
    expression = expression.replace('&&', ' and ').replace('||', ' or ')
    expression = re.sub(r'!(?!=)', ' not ', expression)
    return bool(eval(expression.strip(), {'__builtins__': {}}, {}))


def states(stage='watch', **changes):
    result = {'needs.plan.result': 'success', 'needs.plan.outputs.stage': stage,
              'needs.plan.outputs.track': str(stage in ('watch', 'translate', 'full')).lower(),
              'needs.resolve-target.result': 'success', 'needs.resolve-target.outputs.has_update': 'false',
              'needs.freeze.result': 'skipped', 'needs.translate.result': 'success',
              'needs.translate.outputs.ready': 'true', 'needs.translate.outputs.published': 'true',
              'needs.release.result': 'success', 'needs.release.outputs.pushed': 'true',
              'needs.gateway.result': 'success', 'needs.plan.outputs.deploy': 'false'}
    result.update(changes)
    return result


@pytest.mark.parametrize('stage', ['watch', 'translate', 'release', 'gateway', 'full'])
def test_manual_modes_have_explicit_scopes(stage):
    result = plan('workflow_dispatch', stage)
    assert result['track'] is (stage in ('watch', 'translate', 'full'))
    assert result['deploy'] is (stage in ('gateway', 'full'))


def test_push_never_spends_model_tokens_and_detects_gateway_changes():
    assert plan('push', changed=['locales/story/a.jsonl']) == {'stage': 'release', 'track': False, 'deploy': False}
    assert plan('push', changed=['asset-server/cloudflare/src/index.js'])['deploy']
    assert plan('push', changed=['generated/r2-storage.json'])['deploy']
    with pytest.raises(ValueError):
        plan('workflow_dispatch', 'unknown')


@pytest.mark.workflow_contract
def test_only_three_entry_points_and_no_dispatch_chains():
    entries = set()
    for path in FLOWS.glob('*.yml'):
        doc = workflow(path.name)
        triggers = doc.get('on', doc.get(True))
        if path.name == 'r2-gc.yml':
            # Dedicated weekly R2 retention maintenance workflow; does not enter production dispatch chains.
            assert set(triggers) == {'schedule', 'workflow_dispatch'}
            continue
        assert 'schedule' not in triggers  # the external scheduler remains the clock
        if 'workflow_dispatch' in triggers:
            entries.add(path.name)
    assert entries == {'auto-track-jp-assets.yml', 'validate-localization.yml', 'image-model-smoke.yml'}
    assert not (FLOWS / 'workflow-patch.yml').exists()
    for name in ('assets-generated.yml', 'llm-translate-assets.yml', 'cloudflare-gateway.yml', 'image-localize-assets.yml'):
        child = workflow(name)
        assert set(child.get('on', child.get(True))) == {'workflow_call'}
        assert child['concurrency']['group'] != workflow('auto-track-jp-assets.yml')['concurrency']['group']
        assert child['concurrency']['cancel-in-progress'] is False


@pytest.mark.workflow_contract
@pytest.mark.parametrize('stage,extra,expected', [
    ('watch', {}, False),
    ('watch', {'inputs.daily_housekeeping': 'true'}, True),
    ('watch', {'needs.resolve-target.outputs.has_update': 'true', 'needs.freeze.result': 'success'}, True),
    ('watch', {'needs.resolve-target.outputs.has_update': 'true', 'needs.freeze.result': 'failure'}, False),
    ('full', {'needs.resolve-target.result': 'failure'}, False),
    ('full', {'needs.freeze.result': 'failure'}, False),
    ('translate', {}, True),
    ('translate', {'needs.resolve-target.result': 'skipped'}, False),
    ('release', {'needs.resolve-target.result': 'skipped'}, False),
    ('gateway', {}, False),
])
def test_translation_cannot_run_before_required_freeze_or_failed_tracking(stage, extra, expected):
    job = workflow('auto-track-jp-assets.yml')['jobs']['translate']
    assert evaluate(job['if'], states(stage, **extra)) is expected
    assert job['needs'] == ['plan', 'resolve-target', 'freeze']


@pytest.mark.workflow_contract
@pytest.mark.parametrize('stage,extra,expected', [
    ('release', {'needs.translate.result': 'skipped'}, True),
    ('watch', {}, True),
    ('watch', {'needs.translate.outputs.published': 'false'}, False),
    ('full', {'needs.translate.outputs.published': 'false'}, True),
    ('full', {'needs.translate.outputs.ready': ''}, False),
    ('watch', {'needs.translate.result': 'failure'}, False),
    ('gateway', {'needs.translate.result': 'skipped'}, False),
])
def test_release_requires_verified_ready_localization_or_explicit_existing_results(stage, extra, expected):
    job = workflow('auto-track-jp-assets.yml')['jobs']['release']
    assert evaluate(job['if'], states(stage, **extra)) is expected


@pytest.mark.workflow_contract
@pytest.mark.parametrize('stage,extra,expected', [
    ('release', {}, True),
    ('release', {'needs.release.outputs.pushed': ''}, False),
    ('release', {'needs.release.outputs.pushed': '', 'needs.plan.outputs.deploy': 'true'}, True),
    ('release', {'needs.release.result': 'failure', 'needs.plan.outputs.deploy': 'true'}, False),
    ('release', {'needs.release.outputs.rebuild': 'true', 'needs.plan.outputs.deploy': 'true'}, False),
    ('gateway', {'needs.release.result': 'skipped'}, True),
])
def test_gateway_requires_a_published_release_or_explicit_deploy(stage, extra, expected):
    job = workflow('auto-track-jp-assets.yml')['jobs']['gateway']
    assert evaluate(job['if'], states(stage, **extra)) is expected
    assert job['uses'] == './.github/workflows/cloudflare-gateway.yml'


@pytest.mark.workflow_contract
def test_backlog_continuation_is_after_publication_and_needs_a_truncated_loop():
    job = workflow('auto-track-jp-assets.yml')['jobs']['continue-backlog']
    good = states('translate', **{'needs.translate.outputs.remaining': '50',
                                  'needs.translate.outputs.stopped': 'budget'})
    assert evaluate(job['if'], good)
    assert evaluate(job['if'], dict(good, **{'needs.translate.outputs.stopped': 'max_rounds'}))
    # The translate job retries its own leftovers up to four rounds, so another
    # whole run is only justified when that loop was cut short.  A loop that
    # decided to stop would sample the same rows for the same verdicts, and each
    # re-dispatch pays a full rebuild plus a gateway deployment: asset 1077950
    # spent three of them (~48 minutes) settling three lines.
    for stopped in ('drained', 'no_progress', 'limited', ''):
        assert not evaluate(job['if'], dict(good, **{'needs.translate.outputs.stopped': stopped}))
    for key, value in [('needs.translate.outputs.remaining', '0'),
                       ('needs.gateway.result', 'failure'), ('inputs.max_items', '1')]:
        assert not evaluate(job['if'], dict(good, **{key: value}))
    assert 'gateway' in job['needs']
    assert all('gh workflow run' not in step.get('run', '')
               for child in ('llm-translate-assets.yml', 'cloudflare-gateway.yml')
               for value in workflow(child)['jobs'].values() for step in value.get('steps', []))


@pytest.mark.workflow_contract
def test_checkout_uses_actual_source_then_latest_published_metadata():
    parent = workflow('auto-track-jp-assets.yml')['jobs']
    for key in ('resolve-target', 'freeze'):
        checkout = next(s for s in parent[key]['steps'] if s.get('uses', '').startswith('actions/checkout'))
        assert checkout['with']['ref'] == '${{ github.sha }}'
    translate = workflow('llm-translate-assets.yml')['jobs']
    assert translate['prepare']['steps'][0]['with']['ref'] == '${{ github.sha }}'
    assert translate['draft']['steps'][0]['with']['ref'] == '${{ github.sha }}'
    handoff = next(s for s in translate['prepare']['steps'] if s.get('id') == 'handoff')
    assert 'git rev-parse HEAD' in handoff['run']
    for child, job in [('assets-generated.yml', 'build'), ('cloudflare-gateway.yml', 'deploy')]:
        checkout = next(s for s in workflow(child)['jobs'][job]['steps'] if s.get('uses', '').startswith('actions/checkout'))
        assert checkout['with']['ref'] == 'main'


@pytest.mark.workflow_contract
def test_assets_generated_native_cli_is_fail_closed_and_source_addressed():
    doc = workflow('assets-generated.yml')
    assert doc['env']['MLTD_ASSET_BACKEND'] == "${{ vars.MLTD_ASSET_BACKEND || 'go' }}"

    build = doc['jobs']['build']
    assert build['env']['MLTD_ASSET_CLI'] == (
        '${{ github.workspace }}/tools/mltd-asset-cli/bin/mltd-asset-cli'
    )
    steps = build['steps']
    by_name = {step.get('name'): step for step in steps}
    names = [step.get('name') for step in steps]

    selector = by_name['Validate asset CLI backend selector']
    assert selector['id'] == 'native'
    assert 'go)' in selector['run']
    assert 'python)' in selector['run']
    assert 'exit 1' in selector['run']

    source = by_name['Compute native CLI source identity']
    assert source['id'] == 'native-source'
    assert 'tools/mltd-asset-cli/go.mod' in source['run']
    assert 'scripts/asset_cli_backend.py' in source['run']
    assert 'tools/mltd-asset-cli/cmd tools/mltd-asset-cli/internal' in source['run']
    assert "! -name '*_test.go'" in source['run']

    condition = (
        "steps.gate.outputs.build == 'true' && "
        "steps.native.outputs.native == 'true'"
    )
    assert by_name['Set up Go for native asset CLI']['uses'] == (
        'actions/setup-go@d8cbb8045d7f43706b9177cceb36c1f91a6644d5'
    )
    assert by_name['Set up Go for native asset CLI']['with']['go-version'] == '1.24.x'
    assert by_name['Set up Go for native asset CLI']['with']['cache'] is False

    restore = by_name['Restore exact native CLI binary']
    assert restore['uses'] == (
        'actions/cache/restore@55cc8345863c7cc4c66a329aec7e433d2d1c52a9'
    )
    assert restore['with']['path'] == 'tools/mltd-asset-cli/bin/mltd-asset-cli'
    assert "runner.os" in restore['with']['key']
    assert "runner.arch" in restore['with']['key']
    assert 'go1.24' in restore['with']['key']
    assert 'steps.native-source.outputs.source_hash' in restore['with']['key']
    assert 'restore-keys' not in restore['with']
    assert restore.get('continue-on-error') is True

    build_cli = by_name['Build native CLI on exact cache miss']
    assert "steps.native-cli-cache.outputs.cache-hit != 'true'" in build_cli['if']
    assert 'mkdir -p tools/mltd-asset-cli/bin' in build_cli['run']
    assert 'CGO_ENABLED=0 go -C tools/mltd-asset-cli build -trimpath' in build_cli['run']
    assert '-o bin/mltd-asset-cli ./cmd/mltd-asset-cli' in build_cli['run']

    smoke = by_name['Smoke-test native CLI before release work']
    assert 'test -x "$MLTD_ASSET_CLI"' in smoke['run']
    assert 'asset_cli_backend.sha256_file' in smoke['run']
    assert 'native hash smoke mismatch' in smoke['run']

    save = by_name['Save exact native CLI binary']
    assert save['uses'] == (
        'actions/cache/save@55cc8345863c7cc4c66a329aec7e433d2d1c52a9'
    )
    assert 'steps.native-cli-cache.outputs.cache-hit != \'true\'' in save['if']
    assert 'steps.native-cli-smoke.outcome == \'success\'' in save['if']
    assert save['with']['key'] == '${{ steps.native-cli-cache.outputs.cache-primary-key }}'
    assert save.get('continue-on-error') is True

    for name in (
        'Compute native CLI source identity',
        'Set up Go for native asset CLI',
        'Restore exact native CLI binary',
        'Build native CLI on exact cache miss',
        'Smoke-test native CLI before release work',
    ):
        assert by_name[name]['if'].startswith(condition)
    assert condition in save['if']

    ordered = (
        'Validate asset CLI backend selector',
        'Decide whether the release is already current',
        'Materialize build inputs after the gate',
        'Compute native CLI source identity',
        'Set up Go for native asset CLI',
        'Restore exact native CLI binary',
        'Build native CLI on exact cache miss',
        'Smoke-test native CLI before release work',
        'Save exact native CLI binary',
        'Install asset pipeline dependencies',
        'Restore retained releases and parsed inputs from R2',
        'Build generated Unity3D release',
        'Upload and verify immutable R2 objects before publishing metadata',
    )
    assert [names.index(name) for name in ordered] == sorted(names.index(name) for name in ordered)


@pytest.mark.workflow_contract
def test_r2_objects_precede_git_metadata_and_deploy_is_a_dag_dependency():
    steps = workflow('assets-generated.yml')['jobs']['build']['steps']
    names = [s.get('name', '') for s in steps]
    assert names.index('Upload and verify immutable R2 objects before publishing metadata') < names.index('Commit reviewed translations and release metadata')
    parent = workflow('auto-track-jp-assets.yml')['jobs']
    assert 'release' in parent['gateway']['needs']
    assert parent['release']['uses'] == './.github/workflows/assets-generated.yml'
    assert parent['translate']['secrets'] == parent['release']['secrets'] == parent['gateway']['secrets'] == 'inherit'
    assert parent['summary']['if'] == 'always()'


@pytest.mark.parametrize('expected,code,version', [('101', 0, 101), ('100', 1, 100)])
def test_source_update_cannot_jump_to_a_version_without_the_freeze_barrier(tmp_path, monkeypatch, expected, code, version):
    import json
    import sys
    import track_jp_assets as tracker
    target = tmp_path / 'asset-version.json'
    target.write_text(json.dumps({'asset_version': 100}))
    monkeypatch.setattr(tracker, 'VERSION_FILE', target)
    monkeypatch.setattr(tracker, 'fetch_matsurihi_versions', lambda: [{'version': 101, 'indexName': 'a.data'}])
    monkeypatch.setattr(sys, 'argv', ['track', '--update', '--expected-latest-version', expected])
    assert tracker.main() == code
    assert json.loads(target.read_text())['asset_version'] == version
