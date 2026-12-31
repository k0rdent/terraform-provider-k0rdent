"""Check the shard shows failure output before a running child exits."""

import os
from pathlib import Path
import selectors
import subprocess
import sys
import tempfile
import unittest


class ShardOutput(unittest.TestCase):
    def test_failure_is_visible_while_go_is_still_running(self):
        script_dir = Path(__file__).resolve().parent
        with tempfile.TemporaryDirectory() as directory:
            path = Path(directory)
            fake_go = path / "go"
            fake_go.write_text(
                "#!/bin/sh\n"
                "printf '%s\\n' '{\"Action\":\"output\",\"Test\":\"TestFirst\","
                "\"Output\":\"--- FAIL: TestFirst\\n\"}'\n"
                "read -r input\n"
                "exit 1\n"
            )
            fake_go.chmod(0o700)
            command = (
                "from test_acceptance_shards import shards\n"
                "from pathlib import Path\n"
                "import sys\n"
                "shards.RECORDS = Path(sys.argv[1])\n"
                "shards.run_shard(['TestFirst', 'TestSecond'], [])\n"
            )
            with subprocess.Popen(
                [sys.executable, "-B", "-c", command, directory],
                cwd=script_dir,
                env={**os.environ, "PATH": directory + os.pathsep + os.environ["PATH"]},
                stdin=subprocess.PIPE,
                stdout=subprocess.PIPE,
            ) as runner, selectors.DefaultSelector() as selector:
                selector.register(runner.stdout, selectors.EVENT_READ)
                ready = selector.select(timeout=5)
                line = runner.stdout.readline() if ready else b""
                _, stderr = runner.communicate(input=b"finish\n", timeout=5)
                self.assertEqual(line, b"--- FAIL: TestFirst\n")
                self.assertEqual(runner.returncode, 1, stderr)
            self.assertFalse((path / "results.txt").exists())
            self.assertFalse((path / "commit.txt").exists())


if __name__ == "__main__":
    unittest.main()
