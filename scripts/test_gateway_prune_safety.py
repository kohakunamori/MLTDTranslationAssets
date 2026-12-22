"""Sampled gateway acceptance must never authorize deleting immutable objects."""
from pathlib import Path
import re

import pytest
import yaml

pytestmark = pytest.mark.workflow_contract
ROOT = Path(__file__).resolve().parents[1]


def gateway_steps():
    document = yaml.safe_load((ROOT / ".github/workflows/cloudflare-gateway.yml").read_text(encoding="utf-8"))
    return document["jobs"]["deploy"]["steps"]


def test_gateway_sample_acceptance_only_plans_retention():
    steps = gateway_steps()
    prune = [step for step in steps if re.search(r"r2_release_storage\.py\s+prune\b", step.get("run", ""))]
    assert len(prune) == 1
    assert "--apply" not in prune[0]["run"]
    assert "python scripts/r2_release_storage.py prune" in prune[0]["run"]


def test_gateway_checkout_includes_python_backend_dependency():
    steps = gateway_steps()
    checkout = next(step for step in steps if step.get("name") == "Checkout the release tree")
    assert "pipelines" in checkout["with"]["sparse-checkout"].splitlines()


def test_gateway_retention_plan_follows_live_proof_and_preserves_stale_head_guard():
    steps = gateway_steps()
    plan = next(i for i, step in enumerate(steps) if "r2_release_storage.py prune" in step.get("run", ""))
    proof = next(i for i, step in enumerate(steps) if "verify_packed_gateway.py" in step.get("run", ""))
    assert proof < plan
    assert "git fetch origin main" in steps[plan]["run"]
    assert "git rev-parse origin/main" in steps[plan]["run"]
    assert "exit 0" in steps[plan]["run"]
    assert steps[plan]["if"] == "steps.guard.outputs.configured == 'true'"


def test_no_automatic_gateway_step_applies_prune():
    for step in gateway_steps():
        assert not re.search(r"\bprune\b[^\n]*--apply\b", step.get("run", "")), step["name"]
