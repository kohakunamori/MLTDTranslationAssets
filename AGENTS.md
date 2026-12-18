# Project Maintenance & CI Rules

## Offline Verification Commands
- **Workflow & contract check** (mandatory after editing `.github/workflows/*.yml`):
  - Validate YAML syntax with Python `yaml.safe_load`.
  - Run `PYTHONPATH=. python -m pytest -q -m "workflow_contract and not slow"` (plus `python -m pytest scripts/test_validate_workflow.py -q -x`).
- **Fast local tier** (excludes `slow` git/subprocess/HTTP sandboxes and `workflow_contract` meta-tests, using `pytest.ini` markers):
  - `PYTHONPATH=. python -m pytest -q -n 4 --dist worksteal -m "not slow and not workflow_contract" scripts pipelines/core pipelines/text asset-server server/tests --ignore=scripts/test_given_name_hint_authority.py --ignore=scripts/test_image_model.py --ignore=scripts/test_scenario_text_layout.py --ignore=scripts/test_assets_generated_index.py`
- **Targeted scenario layout regression**:
  - `python -m pytest scripts/test_scenario_text_layout.py -q -x --maxfail=3`
- **Full offline regression suite** (mirrors `.github/workflows/validate-localization.yml`, does not require `locales/` or `lyrics/`):
  - `PYTHONPATH=. python -m pytest -q -n 4 --dist worksteal scripts pipelines/core pipelines/text asset-server server/tests --ignore=scripts/test_given_name_hint_authority.py --ignore=scripts/test_image_model.py --ignore=scripts/test_scenario_text_layout.py --ignore=scripts/test_assets_generated_index.py`
- **Repository & locale validation** (requires `locales/` and `lyrics/`):
  - `python scripts/validate_repo.py --layout-strict --layout-exceptions manifests/scenario-layout-exceptions.json`
  - `python -m unittest scripts.test_given_name_hint_authority`

## GitHub Actions Rules
- Never use unverified GitHub Actions version tags (verify tags exist upstream before pinning or bumping, e.g. `astral-sh/setup-uv@v10.3.3`, `actions/checkout@v7`).
- Keep `validate` and `regression` sparse-checkout rules intact (`generated/` and `images/` stay excluded; `locales/` and `lyrics/` stay out of `regression`).
- The offline `regression` job discovers tests by directory with explicit `--ignore=` exclusions; keep exclusions documented and minimal.

## Repository Hygiene & Anti-Noise Rules
- **No engineering-process litter in Git**: Never commit one-off agent handoffs (`HANDOFF.md`, `COMMIT_MESSAGE.txt`, `git-log.txt`), pre-revert/backup copies of source or docs, temporary pilot/audit scratch scripts, raw CI/debug dumps, dated point-in-time status/merge snapshots, or unimplemented speculative drafts. Keep all temporary captures, scratch scripts, logs, and experiments in ignored `local-data/` (or OS temp), and clean up temporary git worktrees/branches when finished.
- **Update canonical docs in place**: Keep durable localization, quality-pipeline, and R2/CI findings in their canonical documents rather than creating dated snapshot copies or cross-repository doc backups (each repository owns its own documentation).
- **Retire cleanly — delete, don't hoard**: When a script, pilot, workflow, or doc is superseded, delete it from the working tree and rely on Git history for lookup rather than keeping `research-tools/` or `archive/` dumping grounds. Before deleting, grep for active callers and update `.github/workflows/`, `pytest.ini`, tests, and docs in the same change.
- **Pre-commit hygiene gate**: Check `git status` and `git diff --stat` before committing; every new or retained tracked file must have an active runtime, CI, test, or durable-documentation consumer, with zero scratch leftovers and zero dangling references.
