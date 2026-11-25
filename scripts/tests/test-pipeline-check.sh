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

PYTHONPATH=scripts/lib python3 -B - "$work" <<'PY'
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
from pathlib import Path
import signal
import subprocess
import sys
import threading
from types import SimpleNamespace
from unittest.mock import patch

from pipeline_check import CASES, Failure, Recorder, Run, capacity_blocker, failed_create, json_body, module_config, request


class API(BaseHTTPRequestHandler):
    def do_POST(self):
        assert self.headers["Authorization"] == "Bearer fixture"
        self.rfile.read(int(self.headers["Content-Length"]))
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
            assert request(rec.endpoint + path, "POST", json_body({"id": "other"}), headers)[0] == 201
            assert child.poll() is None, "the recorder killed the runner for an unrelated cluster"
            status, _, body = request(rec.endpoint + path, "POST", json_body({"id": "mine"}), headers)
            assert (status, body) == (201, b'{"uid":"original"}')
            assert child.wait(timeout=2) == -signal.SIGKILL, "the answered create didn't kill the runner"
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


class BlockerRun:
    name = "pipeline-test"
    land = SimpleNamespace(mode="live", collection="/v1/clusters", deadline=1)
    env = {"TF_VAR_cluster_type": "/v1/type", "TF_VAR_node_pool": '{"pool":{"node_count":2}}'}
    row = None
    calls = []

    def api(self, method, path, body=None, expected=()):
        self.calls.append((method, path))
        if method == "POST":
            assert body["id"] == "pipeline-test-b" and body["clusterType"] == "/v1/type"
            assert body["nodePools"] == [{"id": "pool", "nodeCount": 2}]
            self.row = {"state": "active", "uid": "blocker", "tags": body["tags"]}
        if method == "DELETE":
            self.row = None
        return self.row

    def record(self, _):
        pass


run = BlockerRun()
with patch.dict("os.environ", {"PIPELINE_FAILED_CREATE_BLOCKER": "1"}), patch("pipeline_check.time.sleep"):
    try:
        with capacity_blocker(run):
            assert run.row["state"] == "active"
            raise SystemExit(143)
    except SystemExit as error:
        assert error.code == 143
    assert run.row is None and ("DELETE", "/v1/clusters/pipeline-test-b") in run.calls
with patch.dict("os.environ", {"PIPELINE_FAILED_CREATE_BLOCKER": "0"}):
    before = list(run.calls)
    with capacity_blocker(run):
        assert run.calls == before
    assert run.calls == before


class FailedRun:
    land = SimpleNamespace(collection="/v1/clusters")
    rec = SimpleNamespace(rows=[])
    path = "/v1/clusters/test"
    fixture_creates = 0

    adopt = Run.adopt

    def __init__(self, unsafe=False):
        self.unsafe = unsafe
        self.env = {}
        self.count = 0
        self.applies = 0
        self.destroyed = []

    def record(self, _):
        pass

    def configure(self):
        pass

    def create_count(self):
        return self.count

    def plan(self, label):
        assert label == "adopt" and self.env["TF_VAR_adopt_only"] == "true"
        return "", {"resource_changes": [{"mode": "managed", "change": {
            "actions": ["delete", "create"] if self.unsafe else ["update"]}}]}

    def apply(self, label):
        assert label == "adopt"
        self.applies += 1
        return "", 0

    def no_write(self, start):
        assert start == len(self.rec.rows)

    def check_state(self, uid, state):
        assert (uid, state) == (self.uid, "active" if uid == "new" else "failed")

    def observe(self):
        return {"uid": self.uid}

    def destroy(self, uid):
        self.destroyed.append(uid)

    def api(self, method, path, expected):
        assert (method, path, expected) == ("GET", self.path, (404,))

    def verify_backend(self):
        pass

    def cleanup(self):
        pass


def fail_create(run):
    run.count += 1
    run.uid = "old"
    return run.uid


def replace(run, uid):
    assert uid == "old"
    run.count += 1
    run.uid = "new"
    return run.uid


with patch("pipeline_check.fail_create", fail_create), patch("pipeline_check.retry_failed_create", replace):
    run = FailedRun()
    failed_create(run)
    assert run.destroyed == ["old", "new"] and run.count == 3 and run.applies == 2
    run = FailedRun(unsafe=True)
    try:
        failed_create(run)
    except Failure as error:
        assert str(error) == "The adopt plan didn't keep the cluster."
        assert run.applies == 0 and not run.destroyed
    else:
        raise AssertionError("case 11 accepted an adopt replacement")
PY
printf 'Pipeline script checks passed.\n'
