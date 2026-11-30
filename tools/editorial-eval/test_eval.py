import json
import os
import tempfile
import unittest
from pathlib import Path
from unittest.mock import patch

import fixture as workflow


class EditorialEvalTests(unittest.TestCase):
    def test_accept_requires_every_case_to_pass(self):
        with tempfile.TemporaryDirectory() as tmp:
            out = Path(tmp) / "out"
            plan = {"out": str(out), "schema": str(Path(tmp) / "policy.md")}
            Path(plan["schema"]).write_text("policy")
            workflow.stage(plan, "init")
            iteration = out / "round-1"
            iteration.mkdir()
            (iteration / "schema.md").write_text("candidate")
            case = {"checks": ["keep the ending"], "pages": {"story.md": "ending"}}
            workflow.write_json(iteration / "evidence.json", [case, case])
            row = {"id": 1, "passed": True, "reason": "checked", "evidence": "ending"}
            for passed in (False, True):
                grades = [[row], [dict(row, passed=passed)]]
                with patch.dict(os.environ, GRADES=json.dumps(grades)), patch("builtins.print"):
                    workflow.stage(plan, "grade")
                    if passed:
                        workflow.stage(plan, "accept")
                        self.assertEqual((out / "accepted.md").read_text(), "candidate")
                    else:
                        with self.assertRaises(ValueError):
                            workflow.stage(plan, "accept")
                        self.assertFalse((out / "accepted.md").exists())
            self.assertEqual(Path(plan["schema"]).read_text(), "policy")

    def test_seed_rebinds_only_the_single_source(self):
        seed = "---\ntitle: S\nknowl:\n  id: entities/example\n  source_refs: [git:old]\n---\n# Body\n"
        copy = workflow.fixture_page(seed, "abc")
        _, header, body = copy.split("---\n", 2)
        self.assertEqual(body, "# Body\n")
        self.assertEqual(workflow.yaml.safe_load(header), {"title": "S", "knowl": {
            "id": "entities/example", "source_refs": [
                "wiki-filesystem:editorial-eval/article.md@ba7816bf8f01cfea414140de5dae2223b00361a396177a9cb410ff61f20015ad"]}})
        with self.assertRaises(ValueError):
            workflow.fixture_page(seed.replace("[git:old]", "[git:old, git:other]"), "abc")

    def test_rejects_fabricated_evidence(self):
        with self.assertRaises(ValueError):
            workflow.validate([{"id": 1, "passed": True, "reason": "found", "evidence": "made up"}],
                              {1: "kept fact"}, {"p.md": "original passage"})

    def test_rejects_ambiguous_edits(self):
        with self.assertRaises(ValueError):
            workflow.revise("a rule, a rule", [{"old": "a rule", "new": "new"}])
