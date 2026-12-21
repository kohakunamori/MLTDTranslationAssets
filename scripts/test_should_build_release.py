"""Offline tests for the generated-release reuse gate.

Nothing here touches the network: every case builds a throwaway git repository
and asserts the decision the build workflow would act on.
"""
from __future__ import annotations

import json
import subprocess
import tempfile
import unittest
from pathlib import Path
from unittest.mock import patch

import pytest

import should_build_release as tool


@pytest.mark.slow
class ReleaseGateTests(unittest.TestCase):
    def setUp(self) -> None:
        self._tmp = tempfile.TemporaryDirectory()
        self.root = Path(self._tmp.name)
        self._git("init", "-q")
        self._git("config", "user.email", "tests@example.invalid")
        self._git("config", "user.name", "tests")
        for path, body in (
            ("manifests/asset-version.json",
             json.dumps({"client_version": "9.0.0", "asset_version": 100}) + "\n"),
            ("locales/master/rows.jsonl", '{"bundle":"a.gtx","item_key":"k","zh":"你好"}\n'),
            ("pipelines/text/writer.py", "WRITER = 1\n"),
            ("schema/rows.schema.json", "{}\n"),
            ("images/.keep", "\n"),
            ("lyrics/.keep", "\n"),
            ("scripts/build_generated_release.py", "# builder\n"),
            ("scripts/assets_generated_index.py", "# store\n"),
            ("scripts/promote_merged_locales.py", "# promote\n"),
            ("scripts/build_portal_resource_manifest.py", "# portal\n"),
            ("scripts/asset_cli_backend.py", "# adapter\n"),
            ("tools/mltd-asset-cli/go.mod", "module test.local/assetcli\n\ngo 1.24\n"),
            ("tools/mltd-asset-cli/cmd/mltd-asset-cli/main.go", "package main\n"),
            ("tools/mltd-asset-cli/cmd/mltd-asset-cli/main_test.go", "package main\n"),
            ("tools/mltd-asset-cli/internal/digest/digest.go", "package digest\n"),
            ("tools/mltd-asset-cli/internal/digest/digest_test.go", "package digest\n"),
        ):
            target = self.root / path
            target.parent.mkdir(parents=True, exist_ok=True)
            target.write_text(body, encoding="utf-8")
        self._git("add", "-A")
        self._git("commit", "-q", "-m", "inputs")
        self.built_from = self._git("rev-parse", "HEAD").stdout.strip()
        self._write_release(self.built_from)
        self._git("add", "-A")
        self._git("commit", "-q", "-m", "release")

    def tearDown(self) -> None:
        self._tmp.cleanup()

    def _git(self, *args: str) -> subprocess.CompletedProcess[str]:
        return subprocess.run(["git", "-C", str(self.root), *args],
                              capture_output=True, text=True, check=True)

    def _write_release(self, built_from: str, *, build_status: str = "success",
                       asset_version: int = 100) -> None:
        target = self.root / "generated" / "100" / "manifest.json"
        target.parent.mkdir(parents=True, exist_ok=True)
        target.write_text(json.dumps({
            "asset_version": asset_version, "build_status": build_status,
            "translation_commit": built_from,
        }) + "\n", encoding="utf-8")

    def decide(self, **kwargs) -> dict:
        with patch.object(tool, "ROOT", self.root):
            return tool.decide(**kwargs)

    def test_an_up_to_date_release_is_skipped(self):
        decision = self.decide()
        self.assertFalse(decision["build"], decision)
        self.assertEqual(decision["differences"], [])

    def test_all_input_digests_use_two_git_tree_reads(self):
        with patch.object(tool, "git", wraps=tool.git) as calls:
            self.assertFalse(self.decide()["build"])
        tree_calls = [call for call in calls.call_args_list if call.args[0] == "ls-tree"]
        self.assertEqual(len(tree_calls), 2)

    def test_a_tree_read_error_cannot_skip_a_release(self):
        original = tool.git
        def git(*args):
            if args[0] == "ls-tree":
                return subprocess.CompletedProcess(args, 1, "", "failed")
            return original(*args)
        with patch.object(tool, "git", side_effect=git):
            self.assertTrue(self.decide()["build"])

    @pytest.mark.workflow_contract
    def test_metadata_checkout_can_skip_then_materialize_only_needed_binaries(self):
        import yaml
        workflow = yaml.safe_load((Path(tool.__file__).resolve().parents[1] /
                                  ".github/workflows/assets-generated.yml").read_text(encoding="utf-8"))
        checkout = workflow["jobs"]["build"]["steps"][0]["with"]
        self.assertEqual(checkout["filter"], "blob:none")
        self.assertFalse(checkout["sparse-checkout-cone-mode"])
        binaries = ("generated/objects/sha256/object", "generated/build-inputs/text/cache.json.gz",
                    "images/translated/a.png", "image-overlay/100/jp-android/a.unity3d")
        for name in binaries:
            path = self.root / name
            path.parent.mkdir(parents=True, exist_ok=True)
            path.write_bytes(b"fixture")
        self._git("add", "-A")
        self._git("commit", "-qm", "binary inputs")
        self._write_release(self._git("rev-parse", "HEAD").stdout.strip())
        self._git("add", "-A")
        self._git("commit", "-qm", "metadata release")
        subprocess.run(["git", "-C", str(self.root), "sparse-checkout", "set", "--no-cone", "--stdin"],
                       input=checkout["sparse-checkout"], text=True, capture_output=True, check=True)
        self.assertTrue((self.root / "generated/100/manifest.json").is_file())
        for name in binaries:
            self.assertFalse((self.root / name).exists(), name)
        self.assertFalse(self.decide()["build"])
        materialize = next(s for s in workflow["jobs"]["build"]["steps"]
                           if s.get("name") == "Materialize build inputs after the gate")
        self.assertIn("git sparse-checkout set --no-cone '/*' '!/images/' '!/image-overlay/'", materialize["run"])
        self._git("sparse-checkout", "set", "--no-cone", "/*", "!/images/", "!/image-overlay/")
        self.assertTrue((self.root / binaries[0]).is_file())
        self.assertTrue((self.root / binaries[1]).is_file())
        self.assertFalse((self.root / binaries[2]).exists())
        self._git("sparse-checkout", "disable")
        self.assertTrue((self.root / binaries[2]).is_file())
        self.assertTrue((self.root / binaries[3]).is_file())

    def test_a_changed_release_input_rebuilds(self):
        (self.root / "locales/master/rows.jsonl").write_text(
            '{"bundle":"a.gtx","item_key":"k","zh":"再会"}\n', encoding="utf-8")
        self._git("add", "-A")
        self._git("commit", "-q", "-m", "translation")
        decision = self.decide()
        self.assertTrue(decision["build"])
        self.assertIn("locales", decision["differences"])
        self.assertIn("locales", decision["reason"])

    def test_an_unrelated_script_change_is_reused(self):
        # The whole point of the gate: CI-only edits must not cost a rebuild.
        (self.root / "scripts/test_something.py").write_text("# tests\n", encoding="utf-8")
        (self.root / "docs/note.md").parent.mkdir(parents=True, exist_ok=True)
        (self.root / "docs/note.md").write_text("prose\n", encoding="utf-8")
        self._git("add", "-A")
        self._git("commit", "-q", "-m", "ci only")
        self.assertFalse(self.decide()["build"])

    def test_a_dirty_working_tree_rebuilds(self):
        # promote_merged_locales.py rewrites locales before the gate runs.
        (self.root / "locales/master/rows.jsonl").write_text(
            '{"bundle":"a.gtx","item_key":"k","zh":"审校"}\n', encoding="utf-8")
        decision = self.decide()
        self.assertTrue(decision["build"])
        self.assertIn("locales/master/rows.jsonl", decision["dirty_paths"])

    def test_a_build_relevant_script_change_rebuilds(self):
        (self.root / "scripts/build_generated_release.py").write_text("# builder v2\n", encoding="utf-8")
        self._git("add", "-A")
        self._git("commit", "-q", "-m", "builder")
        decision = self.decide()
        self.assertTrue(decision["build"])
        self.assertIn("scripts/build_generated_release.py", decision["differences"])

    def test_native_production_inputs_rebuild(self):
        changes = {
            "tools/mltd-asset-cli/cmd/mltd-asset-cli/main.go": "package main\n// changed\n",
            "tools/mltd-asset-cli/internal/digest/digest.go": "package digest\n// changed\n",
            "tools/mltd-asset-cli/go.mod": "module test.local/assetcli\n\ngo 1.24\n// changed\n",
            "scripts/asset_cli_backend.py": "# adapter v2\n",
        }
        for path, body in changes.items():
            (self.root / path).write_text(body, encoding="utf-8")
        self._git("add", "-A")
        self._git("commit", "-q", "-m", "native production inputs")

        decision = self.decide()

        self.assertTrue(decision["build"])
        self.assertEqual(
            set(decision["differences"]),
            {
                "tools/mltd-asset-cli/cmd",
                "tools/mltd-asset-cli/internal",
                "tools/mltd-asset-cli/go.mod",
                "scripts/asset_cli_backend.py",
            },
        )

    def test_native_test_only_changes_are_reused(self):
        (self.root / "tools/mltd-asset-cli/cmd/mltd-asset-cli/main_test.go").write_text(
            "package main\n// test-only change\n", encoding="utf-8"
        )
        (self.root / "tools/mltd-asset-cli/internal/digest/digest_test.go").write_text(
            "package digest\n// test-only change\n", encoding="utf-8"
        )
        self._git("add", "-A")
        self._git("commit", "-q", "-m", "native tests")

        decision = self.decide()

        self.assertFalse(decision["build"], decision)
        self.assertEqual(decision["differences"], [])

    def test_a_dirty_native_test_only_change_is_reused(self):
        (self.root / "tools/mltd-asset-cli/cmd/mltd-asset-cli/main_test.go").write_text(
            "package main\n// dirty test-only change\n", encoding="utf-8"
        )

        decision = self.decide()

        self.assertFalse(decision["build"], decision)
        self.assertEqual(decision["dirty_paths"], [])

    def test_missing_release_rebuilds(self):
        (self.root / "generated/100/manifest.json").unlink()
        self.assertTrue(self.decide()["build"])

    def test_a_failed_release_rebuilds(self):
        self._write_release(self.built_from, build_status="failed")
        decision = self.decide()
        self.assertTrue(decision["build"])
        self.assertIn("build_status", decision["reason"])

    def test_a_version_mismatch_rebuilds(self):
        self._write_release(self.built_from, asset_version=99)
        self.assertTrue(self.decide()["build"])

    def test_an_unknown_source_commit_rebuilds(self):
        self._write_release("0" * 40)
        decision = self.decide()
        self.assertTrue(decision["build"])
        self.assertIn("not available", decision["reason"])

    def test_a_path_missing_in_the_built_from_commit_rebuilds(self):
        # Newly added release input: nothing to reuse, even though HEAD matches HEAD.
        (self.root / "lyrics/new.song.json").write_text("{}\n", encoding="utf-8")
        self._git("add", "-A")
        self._git("commit", "-q", "-m", "new lyric input")
        decision = self.decide()
        self.assertTrue(decision["build"])
        self.assertIn("lyrics", decision["differences"])

    def test_the_builds_own_portal_manifest_does_not_force_a_rebuild(self):
        # portal-resource-manifest.json records generated_at and is written by
        # the build itself.  Counting it as an input made every release look
        # stale one build later, so the gate could never skip (found by running
        # the gate against the real repository, not in a unit test).
        portal = self.root / "manifests/portal-resource-manifest.json"
        portal.write_text(json.dumps({"generated_at": "2026-10-08T13:12:29Z"}) + "\n", encoding="utf-8")
        self._git("add", "-A")
        self._git("commit", "-q", "-m", "build portal manifest")
        (portal).write_text(json.dumps({"generated_at": "2026-10-08T15:51:19Z"}) + "\n", encoding="utf-8")
        self._git("add", "-A")
        self._git("commit", "-q", "-m", "build portal manifest again")
        decision = self.decide()
        self.assertFalse(decision["build"], decision)
        self.assertEqual(decision["differences"], [])

    def test_a_dirty_derived_output_does_not_force_a_rebuild(self):
        (self.root / "manifests/portal-resource-manifest.json").write_text("{}\n", encoding="utf-8")
        decision = self.decide()
        self.assertFalse(decision["build"], decision)
        self.assertEqual(decision["dirty_paths"], [])

    def test_a_path_absent_from_the_built_from_commit_rebuilds(self):
        # An input tree that did not exist when the release was built: nothing
        # to compare, so the gate must build rather than guess.
        (self.root / "schema/extra").mkdir(parents=True, exist_ok=True)
        (self.root / "schema/extra/rules.json").write_text("{}\n", encoding="utf-8")
        self._git("add", "-A")
        self._git("commit", "-q", "-m", "schema addition")
        with patch.object(tool, "ROOT", self.root), patch.object(
            tool, "RELEASE_INPUT_TREES", tool.RELEASE_INPUT_TREES + ("schema/extra",)
        ):
            self.assertIsInstance(tool.digest(self.built_from, "schema/extra"), str)
            decision = tool.decide()
        self.assertTrue(decision["build"])
        self.assertIn("schema/extra", decision["differences"])

    def test_force_overrides_a_clean_fingerprint(self):
        decision = self.decide(force=True)
        self.assertTrue(decision["build"])
        self.assertIn("forced", decision["reason"])

    def test_an_unreadable_version_manifest_rebuilds(self):
        (self.root / "manifests/asset-version.json").write_text("{ not json", encoding="utf-8")
        self.assertTrue(self.decide()["build"])


@pytest.mark.workflow_contract
class WorkflowGateTests(unittest.TestCase):
    """The quota-saving gates must survive future workflow edits."""

    ROOT = Path(tool.__file__).resolve().parents[1]

    def _workflow(self, name: str) -> dict:
        import yaml
        return yaml.safe_load((self.ROOT / ".github" / "workflows" / name).read_text(encoding="utf-8"))

    def _steps(self, name: str, job: str = "build") -> list[dict]:
        return self._workflow(name)["jobs"][job]["steps"]

    def test_the_build_workflow_asks_the_gate_first(self):
        steps = self._steps("assets-generated.yml")
        names = [s.get("name") for s in steps]
        gate = next(s for s in steps if s.get("id") == "gate")
        self.assertIn("scripts/should_build_release.py", gate["run"])
        self.assertLess(names.index("Decide whether the release is already current"),
                        names.index("Install asset pipeline dependencies"))

    def test_every_expensive_build_step_is_gated(self):
        steps = self._steps("assets-generated.yml")
        for name in (
            "Install asset pipeline dependencies",
            "Validate translation source",
            "Build generated Unity3D release",
            "Verify generated release",
            "Build portal resource manifest",
            "Commit reviewed translations and release metadata",
            "Restore retained releases and parsed inputs from R2",
            "Upload and verify immutable R2 objects before publishing metadata",
        ):
            step = next(s for s in steps if s.get("name") == name)
            with self.subTest(name):
                self.assertEqual(step.get("if"), "steps.gate.outputs.build == 'true'")

    def test_the_build_workflow_offers_an_explicit_force(self):
        dispatch = self._workflow("assets-generated.yml")["on"]["workflow_call"]
        self.assertIn("force", dispatch.get("inputs", {}))

    def test_official_cache_is_version_bound_and_only_saved_after_a_miss(self):
        steps = self._steps("assets-generated.yml")
        restore = next(s for s in steps if s.get("id") == "official-cache")
        save = next(s for s in steps if s.get("name") == "Save the official object cache")
        self.assertIn("steps.gate.outputs.asset_version", restore["with"]["key"])
        self.assertNotIn("hashFiles", restore["with"]["key"])
        self.assertIn("steps.official-cache.outputs.cache-hit != 'true'", save["if"])
        self.assertIn("success()", save["if"])

    def test_the_translation_workflow_skips_an_empty_queue(self):
        steps = self._steps("llm-translate-assets.yml", job="draft")
        collect = next(s for s in steps if s.get("id") == "collect")
        self.assertIn("queue_size", collect["run"])
        translate = next(s for s in steps if s.get("id") == "translate")
        self.assertEqual(translate.get("if"), "steps.collect.outputs.queue_size != '0'")
        apply_step = next(s for s in steps if s.get("id") == "apply")
        self.assertIn("steps.collect.outputs.queue_size != '0'", apply_step.get("if", ""))
        # Promotion and the commit are deliberately NOT gated on the queue: they
        # also carry a version-manifest bump and drafts left from earlier runs.
        self.assertNotIn("queue_size", str(next(s for s in steps if s.get("id") == "publish").get("if", "")))

    def test_the_build_hands_the_finished_release_to_the_gateway(self):
        """The last mile must not depend on how the build was triggered.

        It used to hang on `workflow_run`, which does not fire for the builds the
        translation workflow dispatches by itself: builds #40, #52, #54 and #62
        produced four release commits and zero gateway deploys, leaving the live
        gateway anchored two releases behind main.  The build therefore dispatches
        the gateway itself, and only after it really pushed a commit -- and the
        `workflow_run` route is gone rather than kept alongside, which would have
        deployed twice for every push-triggered build.
        """
        steps = self._steps("assets-generated.yml")
        publish = next(s for s in steps if s.get("id") == "publish")
        self.assertIn("scripts/publish_generated_release.py", publish["run"])
        self.assertNotIn("git rebase", publish["run"])

        parent = self._workflow('auto-track-jp-assets.yml')
        deploy = parent['jobs']['gateway']
        self.assertEqual(deploy['uses'], './.github/workflows/cloudflare-gateway.yml')
        self.assertIn("needs.release.outputs.pushed == 'true'", deploy['if'])
        self.assertEqual(
            self._workflow("assets-generated.yml").get("permissions", {}).get("actions"),
            "write",
        )

        gateway = self._workflow("cloudflare-gateway.yml")
        # PyYAML 把裸 `on:` 读成布尔键 True，两种都取。
        gateway_triggers = gateway.get("on", gateway.get(True))
        self.assertNotIn("workflow_run", gateway_triggers)
        self.assertEqual(set(gateway_triggers), {'workflow_call'})


class ReleaseGateCliTests(unittest.TestCase):
    def test_cli_prints_a_decision_object(self):
        result = subprocess.run(
            [__import__("sys").executable, str(Path(tool.__file__)), "--force", "true"],
            capture_output=True, text=True, encoding="utf-8",
        )
        self.assertEqual(result.returncode, 0, result.stderr)
        payload = json.loads(result.stdout)
        self.assertTrue(payload["build"])
        self.assertTrue(payload["forced"])


if __name__ == "__main__":
    unittest.main()
