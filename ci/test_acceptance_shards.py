"""Exercise the records merge with artifacts from partial workflow reruns."""

import importlib.util
import json
import os
from pathlib import Path
import subprocess
import tempfile
import unittest
from unittest.mock import patch


SCRIPT = Path(__file__).with_name("acceptance-shards.py")
SPEC = importlib.util.spec_from_file_location("acceptance_shards", SCRIPT)
shards = importlib.util.module_from_spec(SPEC)
SPEC.loader.exec_module(shards)


class MergeAttempts(unittest.TestCase):
    def setUp(self):
        directory = self.enterContext(tempfile.TemporaryDirectory())
        self.records = Path(directory)
        self.enterContext(patch.object(shards, "RECORDS", self.records))
        self.enterContext(patch.dict(os.environ, {"GITHUB_RUN_ATTEMPT": "2"}))
        self.commit = subprocess.check_output(
            ["git", "rev-parse", "HEAD"], cwd=SCRIPT.resolve().parent, text=True
        ).strip()
        self.tests = [["TestFirst"], ["TestSecond"]]

    def artifact(self, attempt, shard, label, commit=None):
        name = self.tests[shard - 1][0]
        artifact = self.records / "shards" / f"acceptance-{attempt}-terraform-1.15.5-{shard}"
        artifact.mkdir(parents=True)
        (artifact / "results.txt").write_text(f"pass {name}\n")
        (artifact / "record.jsonl").write_text(
            json.dumps({"test": name, "cell": "pass", "path": label}) + "\n"
        )
        (artifact / "attributes.tsv").write_text(label + "\n")
        (artifact / "commit.txt").write_text((commit or self.commit) + "\n")
        return artifact

    def merge(self):
        shards.merge(self.tests, "terraform", "1.15.5", True)

    def test_mixes_attempts_and_uses_latest_success_for_each_shard(self):
        self.artifact(1, 1, "first")
        self.artifact(1, 2, "old second")
        self.artifact(2, 2, "new second")
        self.artifact(3, 1, "future")
        self.merge()
        self.assertEqual((self.records / "attributes.tsv").read_text(), "first\nnew second\n")
        rows = [json.loads(line) for line in (self.records / "record.jsonl").read_text().splitlines()]
        self.assertEqual([row["path"] for row in rows], ["first", "new second", ""])
        self.assertEqual(rows[-1]["cell"], "finished")

    def test_rejects_latest_artifact_for_another_commit(self):
        self.artifact(2, 1, "first")
        self.artifact(1, 2, "old second")
        self.artifact(2, 2, "other second", commit="0" * 40)
        with self.assertRaisesRegex(ValueError, "tested commit"):
            self.merge()

    def test_rejects_artifact_with_no_commit(self):
        self.artifact(2, 1, "first")
        (self.artifact(2, 2, "second") / "commit.txt").unlink()
        with self.assertRaisesRegex(ValueError, "tested commit"):
            self.merge()


if __name__ == "__main__":
    unittest.main()
