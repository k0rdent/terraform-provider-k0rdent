#!/usr/bin/env bash
set -euo pipefail
cd "$(dirname "$0")/../.."
work=$(mktemp -d "${TMPDIR:-/tmp}/pipeline-test.XXXXXX")
trap 'rm -f "$work/terraform"; rmdir "$work"' EXIT
cat > "$work/terraform" <<'EOF'
#!/usr/bin/env bash
printf 'Terraform v1.17.2\n'
EOF
chmod +x "$work/terraform"

refuses() {
  local want=$1 out
  shift
  if out=$(env "$@" ./scripts/pipeline-check.sh 2>&1); then
    printf 'Expected refusal: %s\n' "$want" >&2
    exit 1
  fi
  grep -F "$want" <<< "$out"
}
refuses 'Use HashiCorp Terraform 1.15.5' PIPELINE_MODE=fake TF_BIN="$work/terraform"
refuses 'Set PIPELINE_CONFIRM' PIPELINE_MODE=live K0RDENT_ENDPOINT=http://127.0.0.1:1 PIPELINE_CONFIRM=
refuses 'Set an HTTPS or loopback K0RDENT_ENDPOINT' PIPELINE_MODE=live K0RDENT_ENDPOINT=http://example.com
refuses 'Set PIPELINE_FAILED_CREATE_POOL or enable PIPELINE_FAILED_CREATE_BLOCKER, not both.' \
  PIPELINE_MODE=live PIPELINE_FAILED_CREATE_POOL='{"gpu-workers":{"node_count":8}}' PIPELINE_FAILED_CREATE_BLOCKER=1 \
  K0RDENT_ENDPOINT=http://127.0.0.1:1 PIPELINE_CONFIRM=127.0.0.1:1 PIPELINE_PREFIX=fixture \
  K0RDENT_REGION=fixture K0RDENT_PROJECT=fixture REAL_API_CLUSTER_TYPE=fixture TF_BIN="$work/terraform"

PYTHONPATH=scripts/lib python3 -B - "$work" <<'PY'
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
from pathlib import Path
import json
import signal
import subprocess
import sys
import threading

from pipeline_check import CASES, Recorder, json_body, module_config, request


class API(BaseHTTPRequestHandler):
    bodies = []

    def do_POST(self):
        assert self.headers["Authorization"] == "Bearer fixture"
        self.bodies.append(json.loads(self.rfile.read(int(self.headers["Content-Length"]))))
        self.send_response(201)
        self.end_headers()
        self.wfile.write(b'{"uid":"original"}')

    def log_message(self, *_):
        pass


with ThreadingHTTPServer(("127.0.0.1", 0), API) as api:
    thread = threading.Thread(target=api.serve_forever, daemon=True)
    thread.start()
    log = Path(sys.argv[1]) / "api.log"
    child = subprocess.Popen(["sleep", "20"])
    try:
        with Recorder(f"http://127.0.0.1:{api.server_port}", log) as rec:
            path = "/v1/clusters"
            headers = {"Authorization": "Bearer fixture"}
            rec.kill_on_create = (child, path, "mine")
            rec.fail_first_create = path
            assert request(rec.endpoint + "/v1/regions/global/auth/token", "POST", json_body({"grant": "fixture"}), headers)[0] == 201
            assert rec.fail_first_create == path, "the auth POST consumed the cluster create fixture"
            assert request(rec.endpoint + path, "POST", json_body({"id": "other", "displayName": "other"}), headers)[0] == 201
            assert API.bodies[-1]["displayName"] == "fake-create-fails", f"the first cluster POST wasn't rewritten: {API.bodies}"
            assert child.poll() is None, f"the recorder killed the runner for an unrelated cluster: {child.poll()} {API.bodies}"
            status, _, body = request(rec.endpoint + path, "POST", json_body({"id": "mine", "displayName": "mine"}), headers)
            assert (status, body) == (201, b'{"uid":"original"}')
            assert child.wait(timeout=2) == -signal.SIGKILL, "the answered create didn't kill the runner"
            assert API.bodies[-1]["displayName"] == "mine", f"a later cluster POST was rewritten: {API.bodies}"
            assert rec.cluster_writes(path) == [("POST", path, 201), ("POST", path, 201)]
            assert "fixture" not in log.read_text() and "original" not in log.read_text()
    finally:
        if child.poll() is None:
            child.kill()
            child.wait()
        api.shutdown()
        thread.join()
        log.unlink(missing_ok=True)

plain, keyed = module_config(plain=True), module_config()
assert 'backend "http" {}' in plain and 'backend "http" {}' in keyed
assert 'condition     = var.adopt_only || self.state == "active"' in plain
assert 'condition     = var.adopt_only || self.state == "active"' in keyed and 'ephemeral = true' in keyed
assert 'for_each' not in plain and 'import {' not in plain
assert 'for_each          = local.adoptees' in keyed and 'import {' in keyed
assert 'on_create_timeout = "keep"' in keyed
assert CASES[11] == "Create fails"
assert CASES[12] == "Ride out an unanswered write to a held cluster"
assert CASES[13] == "Write the configured token to an older cluster"
assert "Case 12 is fake-only" in " ".join(Path("TESTING.md").read_text().split())
testing = " ".join(Path("TESTING.md").read_text().split())
assert "byte-identical HCL" in testing
assert "Resume with a missing UID" in testing and "Resume without lifecycle state" in testing
assert "Additional fake response fixtures cover identity loss" in testing
for title in ("Resume with a missing UID", "Resume without lifecycle state", "Refresh with a missing UID",
              "Apply with a missing UID", "Resume with remote metadata drift"):
    assert title in testing, title
assert "destroy-absence" in testing and "delete-wait UID" in testing and "later-execution" in testing
assert "HTTP protocol errors" in testing and "fresh 404 near the" in testing
assert "time left after credential minting" in testing

PY
PYTHONPATH=scripts/lib python3 -B scripts/tests/pipeline_cases_test.py
printf 'Pipeline script checks passed.\n'
