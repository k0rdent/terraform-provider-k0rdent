"""Run saved Terraform plans and record only safe API metadata."""

import argparse
import base64
import http.client
from contextlib import contextmanager, nullcontext
from datetime import datetime, timedelta
from email.utils import format_datetime, parsedate_to_datetime
import json
import os
from pathlib import Path
import re
import shlex
import signal
import subprocess
import threading
import time
import urllib.error
import urllib.parse
import urllib.request
import uuid
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer


CLUSTER = "k0rdent_kubernetes_cluster.test"
TAG = "terraform-provider-k0rdent/create-token"
POSTCONDITION = "The cluster isn't active."
CASES = {
    1: "Retry while creating",
    2: "Retry after creation settles",
    3: "Recover after runner loss",
    4: "Delete with a refused version",
    5: "Leave a reused name alone",
    6: "Adopt an already managed cluster before destroy",
    7: "Skip destroy when no cluster exists",
    8: "Refuse a missing or wrong token",
    9: "Move the singleton to the keyed address",
    10: "Delete while creation is still running",
    11: "Create fails",
    12: "Ride out an unanswered write to a held cluster",
    13: "Write the configured token to an older cluster",
}


class Failure(Exception):
    pass


class OwnershipFailure(Failure):
    pass


def require(condition, message):
    if not condition:
        raise Failure(message)


class NoRedirect(urllib.request.HTTPRedirectHandler):
    def redirect_request(self, req, fp, code, msg, headers, newurl):
        return None


OPENER = urllib.request.build_opener(NoRedirect())


def request(url, method, body=None, headers=None, timeout=45):
    req = urllib.request.Request(url, data=body, method=method, headers=headers or {})
    try:
        response = OPENER.open(req, timeout=timeout)
    except urllib.error.HTTPError as err:
        response = err
    with response:
        return response.code, response.headers, response.read()


def json_body(body):
    return json.dumps(body).encode()


class Recorder:
    def __init__(self, upstream, path):
        self.upstream = upstream
        self.path = path
        self.rows = []
        self.kill_on_create = None
        self.fail_first_create = False
        self.failed_create_fixtures = 0
        self.response_fixture = None
        # request_fixture answers a request in the platform's place, before it's
        # forwarded: a (status, headers, body) answer, "drop" to close the
        # connection unanswered, or None to forward it.
        self.request_fixture = None
        self.lock = threading.Lock()
        self.server = ThreadingHTTPServer(("127.0.0.1", 0), self.handler())
        self.thread = threading.Thread(target=self.server.serve_forever, daemon=True)

    def __enter__(self):
        self.thread.start()
        return self

    def __exit__(self, *_):
        self.server.shutdown()
        self.server.server_close()
        self.thread.join()

    @property
    def endpoint(self):
        return f"http://127.0.0.1:{self.server.server_port}"

    def handler(self):
        recorder = self

        class Handler(BaseHTTPRequestHandler):
            def log_message(self, *_):
                pass

            def proxy(self):
                # Reject unrelated local clients before reading their headers or body.
                if self.headers.get("Host") != f"127.0.0.1:{self.server.server_port}" or any(
                    self.headers.get(h) for h in ("Origin", "Sec-Fetch-Mode", "Sec-Fetch-Site")
                ):
                    self.send_error(403)
                    return
                body = self.rfile.read(int(self.headers["Content-Length"])) if "Content-Length" in self.headers else None
                headers = {h: self.headers[h] for h in ("Authorization", "Content-Type", "User-Agent") if h in self.headers}
                path = urllib.parse.urlsplit(self.path).path
                if not self.path.startswith("/v1/"):
                    self.send_error(404)
                    return
                start = time.monotonic()
                if recorder.fail_first_create and self.command == "POST" and path == recorder.fail_first_create:
                    payload = json.loads(body or b"{}")
                    payload["displayName"] = "fake-create-fails"
                    body = json_body(payload)
                    recorder.fail_first_create = False
                    recorder.failed_create_fixtures += 1
                fixed = recorder.request_fixture(self.command, path) if recorder.request_fixture else None
                if fixed == "drop":
                    with recorder.lock:
                        recorder.rows.append((self.command, path, 0))
                    self.close_connection = True
                    return
                if fixed is not None:
                    status, upstream_headers, data = fixed
                else:
                    try:
                        status, upstream_headers, data = request(recorder.upstream + self.path, self.command, body, headers)
                    except (OSError, ValueError):
                        self.send_error(502)
                        return
                if fixed is None and recorder.response_fixture is not None:
                    status, upstream_headers, data = recorder.response_fixture(
                        self.command, path, status, upstream_headers, data)
                with recorder.lock:
                    recorder.rows.append((self.command, path, status))
                    with recorder.path.open("a") as log:
                        print(self.command, path, status, f"{time.monotonic() - start:.3f}s", file=log)
                    if recorder.kill_on_create and self.command == "POST" and 200 <= status < 300:
                        runner, collection, name = recorder.kill_on_create
                        if path == collection and json.loads(body or b"{}").get("id") == name and runner.poll() is None:
                            # The platform answered, but the provider hasn't received that answer yet.
                            runner.kill()
                            recorder.kill_on_create = None
                try:
                    # The platform's Date, so a fixture can set the platform's clock.
                    self.send_response_only(status)
                    self.send_header("Date", upstream_headers.get("Date") or self.date_time_string())
                    for header in ("Content-Type", "Content-Encoding", "Retry-After"):
                        if header in upstream_headers:
                            self.send_header(header, upstream_headers[header])
                    self.end_headers()
                    self.wfile.write(data)
                except (BrokenPipeError, ConnectionResetError):
                    pass

            do_GET = do_POST = do_PATCH = do_PUT = do_DELETE = proxy

        return Handler

    def cluster_writes(self, collection, start=0):
        return [r for r in self.rows[start:] if r[0] in ("POST", "PATCH", "PUT", "DELETE")
                and (r[1] == collection or r[1].startswith(collection + "/"))]


def guide_blocks():
    guide = Path("docs/guides/import.md").read_text().split("## Recover a cluster after a lost runner\n", 1)[1]
    blocks = re.findall(r"```hcl\n(.*?)\n```", guide.split("\n## ", 1)[0], re.S)
    module, move = blocks
    require(move.startswith("moved {\n"), "The guide is missing the moved block.")
    return module, move


def module_config(plain=False):
    module, _ = guide_blocks()
    module = module.replace('terraform {', 'terraform {\n  backend "http" {}', 1)
    module = module.replace('  cluster_type      = "/v1/regions/us-texas-1/compute/cluster-types/gpu-training"',
                            '  cluster_type      = var.cluster_type')
    module = module.replace('  display_name      = "acceptance"', '  display_name      = var.display_name')
    module = re.sub(r'  node_pool = \{\n.*?\n  \}', '  node_pool = var.node_pool', module, count=1, flags=re.S)
    module = module.replace('    create = "10m"', '    create = var.create_timeout')
    if plain:
        begin = module.index('data "k0rdent_kubernetes_clusters"')
        end = module.index('resource "k0rdent_kubernetes_cluster"', begin)
        module = module[:begin] + module[end:]
        module = module.replace('  for_each          = local.adoptees\n', '')
        for old, new in (("each.key", "var.cluster_id"), ("each.value.region", "var.region"),
                         ("each.value.project", "var.project")):
            module = module.replace(old, new)
    return module + '''

variable "cluster_type"   { type = string }
variable "display_name"   { type = string }
variable "node_pool"      { type = map(object({ node_count = number })) }
variable "create_timeout" { type = string }
'''


class Landscape:
    def __init__(self, mode):
        self.mode = mode
        self.region = os.environ["K0RDENT_REGION"]
        self.project = os.environ["K0RDENT_PROJECT"]
        self.upstream = os.environ["K0RDENT_ENDPOINT"].rstrip("/")
        url = urllib.parse.urlsplit(self.upstream)
        require(url.username is None and not url.query and not url.fragment and not url.path,
                "Use a base endpoint without a path, credentials, query, or fragment.")
        region_path = "/v1/regions/" + urllib.parse.quote(self.region, safe="")
        self.collection = region_path + f"/projects/{urllib.parse.quote(self.project, safe='')}/compute/clusters"
        self.cluster_type = region_path + "/compute/cluster-types/" + urllib.parse.quote(os.environ["REAL_API_CLUSTER_TYPE"], safe="")
        self.deadline = float(os.environ.get("PIPELINE_WAIT_SECONDS", "900"))
        self.prefix = os.environ.get("PIPELINE_PREFIX", "pipeline")
        require(re.fullmatch(r"[a-z][a-z0-9-]{0,35}", self.prefix), "Use a lowercase cluster id prefix of up to 36 characters.")
        self.run_id = uuid.uuid4().hex[:12]
        self.token = None
        self.token_until = 0

    def credentials(self, endpoint, timeout=45):
        if not self.token or time.monotonic() >= self.token_until:
            if os.environ.get("K0RDENT_CLIENT_ID"):
                body = {"grant_type": "client_credentials", "client_id": os.environ["K0RDENT_CLIENT_ID"],
                        "client_secret": os.environ["K0RDENT_CLIENT_SECRET"]}
            else:
                body = {"grant_type": "api_key", "api_key": os.environ["K0RDENT_API_KEY"]}
            status, _, data = request(endpoint + "/v1/regions/global/auth/token", "POST", json_body(body),
                                      {"Content-Type": "application/json"}, timeout=timeout)
            require(status == 200, f"Token mint answered HTTP {status}.")
            result = json.loads(data)
            self.token = result["access_token"]
            self.token_until = time.monotonic() + max(0, int(result.get("expires_in", 120)) - 30)
        return {"Authorization": "Bearer " + self.token, "Content-Type": "application/json"}


class Run:
    def __init__(self, landscape, root, tf, number, log):
        self.land = landscape
        self.root = root
        self.tf = tf
        self.number = number
        self.log = log
        self.owned = set()
        self.suffix = ""
        self.proc = None
        self.step = 0
        self.fixture_creates = 0
        self.rec = Recorder(self.land.upstream, root / "api.log")

    @property
    def name(self):
        return f"{self.land.prefix}-{self.land.run_id}-{self.number}{self.suffix}"

    @property
    def path(self):
        return self.land.collection + "/" + self.name

    def record(self, message):
        print(message, file=self.log, flush=True)

    def configure(self, plain=False):
        self.case_dir = self.root / self.name
        self.case_dir.mkdir()
        self.config = self.case_dir / "main.tf"
        self.config.write_text(module_config(plain))
        self.token = uuid.uuid4().hex
        self.cleanup_ready = False
        self.backend = (self.root.parent / "backend.url").read_text().strip() + "/" + self.name
        self.env = {k: v for k, v in os.environ.items() if not k.startswith(("TF_VAR_", "TF_CLI_ARGS", "TF_HTTP_", "TF_LOG"))
                    and k not in ("TF_DATA_DIR", "TF_WORKSPACE", "TF_PLUGIN_CACHE_DIR", "TF_REATTACH_PROVIDERS")}
        self.env.update(K0RDENT_ENDPOINT=self.rec.endpoint, TF_HTTP_USERNAME="terraform",
                        TF_HTTP_PASSWORD=os.environ["TF_HTTP_PASSWORD"], TF_HTTP_ADDRESS=self.backend,
                        TF_HTTP_LOCK_ADDRESS=self.backend, TF_HTTP_UNLOCK_ADDRESS=self.backend,
                        TF_VAR_cluster_id=self.name, TF_VAR_region=self.land.region, TF_VAR_project=self.land.project,
                        TF_VAR_cluster_type=self.land.cluster_type, TF_VAR_display_name=self.name,
                        TF_VAR_create_token=self.token, TF_VAR_adopt_only="false",
                        TF_VAR_create_timeout=os.environ.get("PIPELINE_CREATE_TIMEOUT", "10m"),
                        K0RDENT_POLL_INTERVAL=os.environ.get("PIPELINE_POLL_INTERVAL", "100ms" if self.land.mode == "fake" else "500ms"))
        catalog = self.api("GET", self.land.cluster_type, expected=(200,))
        pools = {p["id"]: {"node_count": p.get("nodeCountMin") or 0} for p in catalog["nodePools"]}
        if self.land.mode == "fake":
            pools["gpu-workers"]["node_count"] = 2
        elif os.environ.get("PIPELINE_NODE_POOL"):
            pools = json.loads(os.environ["PIPELINE_NODE_POOL"])
        self.env["TF_VAR_node_pool"] = json.dumps(pools)
        self.require_gone()
        self.cleanup_ready = True
        self.cli("init", "-input=false")

    def cli(self, *args, want=0, kill=False):
        command = [self.tf, *args, "-no-color"]
        self.record("- Command: `" + shlex.join(command) + "`")
        self.step += 1
        path = self.case_dir / f"{self.step:02d}-{args[0]}.log"
        start = time.monotonic()
        with path.open("w") as out, self.rec.lock:
            self.proc = subprocess.Popen(command, cwd=self.case_dir, env=self.env, stdout=out,
                                         stderr=subprocess.STDOUT, start_new_session=True)
            if kill:
                self.rec.kill_on_create = (self.proc, self.land.collection, self.name)
        try:
            code = self.proc.wait(timeout=self.land.deadline + 60)
        except subprocess.TimeoutExpired:
            self.record(f"  - Timed out after {time.monotonic() - start:.3f} s.")
            raise
        finally:
            with self.rec.lock:
                recorder_killed_runner = self.rec.kill_on_create is None
                self.rec.kill_on_create = None
            # Terraform's provider processes belong to this command's own group.
            if self.proc.poll() is None:
                try:
                    os.killpg(self.proc.pid, signal.SIGKILL)
                except (ProcessLookupError, PermissionError):
                    self.proc.kill()
                self.proc.wait()
        display_code = 128 - code if code < 0 else code
        self.record(f"  - Exit: {display_code}. Time: {time.monotonic() - start:.3f} s.")
        if kill:
            require(recorder_killed_runner, "The recorder didn't see an accepted create before the process ended.")
            self.record("  - Recorder sent SIGKILL after the platform answered the cluster POST.")
        text = path.read_text()
        for line in text.splitlines():
            if re.match(r"(?:Plan:|No changes\.|Apply complete!|Changes to Outputs:|Error:|Warning:|\s*# (?:.* has moved to|\(moved from ))", line):
                self.record("  - `" + line.strip().replace("`", "'") + "`")
        expected = want if isinstance(want, tuple) else (want,)
        shown = "/".join(str(128 - value if value < 0 else value) for value in expected)
        require(code in expected, f"{args[0]} returned {display_code}, expected {shown}. See {path.name}.")
        return text, code

    def plan(self, label, *args, want=0):
        out, _ = self.cli("plan", "-input=false", "-out=" + label + ".tfplan", *args, want=want)
        if want != 1:
            plan = self.case_dir / (label + ".tfplan")
            # The CLI's JSON view includes the materialized plan, including variables.
            rendered, _ = self.cli("show", "-json", plan.name)
            require(self.token not in rendered, "The create token reached a saved plan.")
            return out, json.loads(rendered)
        return out, None

    def apply(self, label, **kwargs):
        return self.cli("apply", "-input=false", label + ".tfplan", **kwargs)

    def state(self):
        out, _ = self.cli("state", "pull")
        raw = out.strip()
        require(self.token not in raw, "The create token reached Terraform state.")
        return [(r, i) for r in (json.loads(raw).get("resources", []) if raw else [])
                if r["mode"] == "managed" for i in r.get("instances", [])]

    def check_state(self, uid, status="active", keyed=True):
        rows = self.state()
        require(len(rows) == 1, f"Expected one managed state instance, got {len(rows)}.")
        resource, row = rows[0]
        expect_key = self.name if keyed else None
        require(resource["type"] + "." + resource["name"] == CLUSTER and row.get("index_key") == expect_key,
                "Terraform recorded the wrong cluster address.")
        require(row.get("status") != "tainted" and row["attributes"]["uid"] == uid and row["attributes"]["state"] == status,
                f"State didn't hold the untainted {status} cluster with UID {uid}.")
        self.record(f"- State: UID `{uid}`, `{status}`, untainted.")

    def api(self, method, path, payload=None, expected=(200,), timeout=45, deadline=None):
        # A caller's absolute deadline, so no delay before this call moves it.
        if deadline is None:
            deadline = time.monotonic() + timeout
        if deadline <= time.monotonic():
            raise TimeoutError(f"No time was left for {method} {path}. Nothing was sent.")
        headers = self.land.credentials(self.rec.endpoint, timeout=deadline - time.monotonic())
        remaining = deadline - time.monotonic()
        if remaining <= 0:
            raise TimeoutError(f"No time was left for {method} {path} after minting credentials. Nothing was sent.")
        start = time.monotonic()
        status, _, data = request(self.rec.endpoint + path, method, None if payload is None else json_body(payload), headers,
                                  timeout=remaining)
        self.record(f"- API `{method} {path}`: HTTP {status}. Time: {time.monotonic() - start:.3f} s.")
        if method == "POST" and path == self.land.collection:
            self.fixture_creates += 1
        require(status in expected, f"{method} {path} answered HTTP {status}, expected {expected}.")
        if not 200 <= status < 300:
            return None
        if method == "GET":
            # Only a 404 is absence. Any other 200 shape is a failed read.
            row = json.loads(data) if data else None
            require(isinstance(row, dict), f"GET {path} answered HTTP {status} without a JSON object.")
            return row
        return json.loads(data) if data else None

    def read(self):
        row = self.api("GET", self.path, expected=(200, 404))
        if row is not None and row.get("state") == "deleted":
            return None
        return row

    def require_gone(self):
        require(self.read() is None, "The API still has a cluster under this id.")
        self.record("- Platform UID: absent.")

    def wait(self, state):
        start = time.monotonic()
        while time.monotonic() - start < self.land.deadline:
            row = self.read()
            if (row or {}).get("state") == state:
                self.record(f"- Platform UID: `{(row or {}).get('uid', 'absent')}`, {state or 'gone'}. Wait: {time.monotonic() - start:.3f} s.")
                return row
            require(not row or row.get("state") != "failed" or state is None, "The platform reports a failed cluster.")
            time.sleep(0.1 if self.land.mode == "fake" else 1)
        raise Failure(f"The platform didn't reach {state or 'gone'} before the wait expired.")

    def observe(self):
        row = self.read()
        require(row and row.get("uid"), "The platform didn't return a cluster UID.")
        self.record(f"- Platform UID: `{row['uid']}`, `{row['state']}`.")
        return row

    def create(self, keyed=True):
        self.plan("create")
        self.apply("create")
        uid = self.observe()["uid"]
        self.owned.add(uid)
        self.check_state(uid, keyed=keyed)
        return uid

    def seed(self, token):
        payload = {"id": self.name, "displayName": self.env["TF_VAR_display_name"],
                   "clusterType": self.env["TF_VAR_cluster_type"], "nodePools": [
                       {"id": name, "nodeCount": p["node_count"]}
                       for name, p in json.loads(self.env["TF_VAR_node_pool"]).items()]}
        if token is not None:
            payload["tags"] = {TAG: token}
        row = self.api("POST", self.land.collection, payload, (200, 201, 202)) or {}
        if row.get("uid"):
            self.owned.add(row["uid"])
        row = self.wait("active")
        self.owned.add(row["uid"])
        return row["uid"]

    def writes(self, start=0):
        return self.rec.cluster_writes(self.land.collection, start)

    def no_write(self, start):
        require(not self.writes(start), f"Terraform sent cluster writes: {self.writes(start)}.")
        self.record("- Recorder: no platform writes during plan and apply.")

    def create_count(self):
        return sum(m == "POST" and p == self.land.collection for m, p, _ in self.writes())

    def creates(self, want):
        count = self.create_count()
        require(count == want, f"Recorder saw {count} create requests, expected {want}.")

    def adopt(self):
        self.env["TF_VAR_adopt_only"] = "true"
        start = len(self.rec.rows)
        out, plan = self.plan("adopt")
        require(actions(plan) in ([], [["update"]]), "The adopt plan didn't keep the cluster.")
        applied, _ = self.apply("adopt")
        require_no_manual_recovery(out + "\n" + applied)
        self.no_write(start)
        return out, plan

    def destroy(self, expected=1, uid=None):
        if not self.state():
            require(expected == 0, "The delete flow lost the managed cluster before destroy.")
            self.record("- Destroy skipped because Terraform state had no managed instances.")
            return
        require(expected != 0, "The delete flow would destroy a cluster it doesn't own.")
        out, plan = self.plan("destroy", "-destroy")
        require_no_manual_recovery(out)
        require(actions(plan) == [["delete"]], "The destroy plan didn't delete exactly one cluster.")
        if uid is not None:
            require(changes(plan)[0]["change"]["before"]["uid"] == uid,
                    f"The destroy plan didn't target UID {uid}.")
            self.record(f"- Destroy plan targets UID `{uid}`.")
        applied, _ = self.apply("destroy")
        require_no_manual_recovery(applied)
        require(not self.state(), "Destroy left a managed instance in Terraform state.")
        self.require_gone()

    def cleanup(self):
        row = self.read()
        if row is None:
            return
        require(row["uid"] in self.owned or (row.get("tags") or {}).get(TAG) == self.token,
                f"Cleanup refused cluster {self.name} with unrecognized UID {row['uid']}.")
        self.record(f"- Cleanup outside Terraform for fixture UID `{row['uid']}`.")
        if row["state"] == "creating":
            execution = (row.get("operation") or {}).get("executionId")
            if execution:
                self.api("POST", self.path + "/cancel", {"executionId": execution}, (200, 202, 204, 409))
        start = time.monotonic()
        while time.monotonic() - start < self.land.deadline:
            current = self.read()
            if current is None:
                return
            require(current["uid"] == row["uid"], "Cleanup stopped because the platform UID changed.")
            if current["state"] != "deleting":
                self.api("DELETE", self.path, expected=(200, 202, 204, 404, 409))
            time.sleep(0.1 if self.land.mode == "fake" else 1)
        raise Failure("Cleanup didn't remove the fixture cluster.")

    def reclaim_backend_lock(self):
        auth = base64.b64encode(("terraform:" + self.env["TF_HTTP_PASSWORD"]).encode()).decode()
        headers = {"Authorization": "Basic " + auth, "Content-Type": "application/json"}
        start = time.monotonic()
        status, _, body = request(self.backend, "LOCK", json_body({"ID": str(uuid.uuid4())}), headers)
        self.record(f"- Backend `LOCK` probe for the dead runner: HTTP {status}. Time: {time.monotonic() - start:.3f} s.")
        require(status == 423 and json.loads(body).get("ID"), "The dead runner didn't leave a held HTTP lock.")
        start = time.monotonic()
        status, _, _ = request(self.backend, "UNLOCK", body, headers)
        self.record(f"- Backend `UNLOCK` after confirming runner death: HTTP {status}. Time: {time.monotonic() - start:.3f} s.")
        require(status == 200, "The backend couldn't reclaim the dead runner's lock.")

    def verify_backend(self):
        lines = (self.root.parent / "backend.log").read_text().splitlines()
        methods = [line.split()[-2] for line in lines if line.endswith(" /" + self.name)]
        require("LOCK" in methods and "UNLOCK" in methods and "GET" in methods, "Terraform didn't use locked HTTP state.")
        self.record(f"- HTTP backend for `{self.name}`: " + ", ".join(f"{method} {methods.count(method)}" for method in ("GET", "POST", "LOCK", "UNLOCK")) + ".")


def changes(plan):
    return [r for r in plan.get("resource_changes", []) if r.get("mode") == "managed"]


def actions(plan):
    return [r["change"]["actions"] for r in changes(plan) if r["change"]["actions"] != ["no-op"]]


def timed_out_create(run, fake_display="fake-creates-slowly"):
    run.configure()
    run.env["TF_VAR_create_timeout"] = os.environ.get("PIPELINE_SHORT_TIMEOUT", "1s")
    if run.land.mode == "fake":
        run.env["TF_VAR_display_name"] = fake_display
    run.plan("timeout")
    out, _ = run.apply("timeout", want=1)
    require_wait_failure(out)
    row = run.observe()
    uid = row["uid"]
    run.owned.add(uid)
    run.check_state(uid, "creating")
    run.creates(1)
    return row


def require_wait_failure(out):
    require(POSTCONDITION in out and "is still being created" in out,
            "The apply didn't report that creation was still running and fail the active postcondition.")


def retry_until_active(run, uid):
    deadline = time.monotonic() + run.land.deadline
    attempt = 1
    while time.monotonic() < deadline:
        label = f"retry-{attempt}"
        out, plan = run.plan(label)
        if attempt == 1 or actions(plan):
            require(actions(plan) == [["update"]] and changes(plan)[0]["change"]["after_unknown"].get("state") is True,
                    "The retry didn't plan an in-place wait with unknown state.")
        else:
            require("No changes." in out, "The settled retry didn't plan cleanly.")
        out, code = run.apply(label, want=(0, 1))
        run.creates(1)
        if code == 0:
            return
        require_wait_failure(out)
        run.check_state(uid, "creating")
        require(run.observe()["uid"] == uid, "The timed-out retry changed the platform UID.")
        attempt += 1
    raise Failure("The create didn't settle within the retry window.")


def timeout_retry(run, still_running):
    row = timed_out_create(run)
    uid = row["uid"]
    if still_running:
        require(row["state"] == "creating", "The cluster already settled before the retry.")
        retry_until_active(run, uid)
    else:
        run.wait("active")
        out, plan = run.plan("retry")
        require(not actions(plan) and "No changes." in out, "The settled cluster didn't yield a no-change retry.")
        run.apply("retry")
    run.check_state(uid)
    require(run.observe()["uid"] == uid, "The retry changed the platform UID.")
    out, plan = run.plan("empty", "-detailed-exitcode")
    require(not actions(plan) and "No changes." in out, "The plan after recovery wasn't empty.")
    run.creates(1)
    run.adopt()
    run.destroy()


def lost_runner(run):
    run.configure()
    run.plan("killed")
    run.apply("killed", kill=True, want=-signal.SIGKILL)
    uid = run.observe()["uid"]
    run.owned.add(uid)
    require(not run.state(), "Terraform recorded the cluster before the kill.")
    run.reclaim_backend_lock()
    out, _ = run.plan("recover")
    warning = plan_text(out)
    require(all(text in warning for text in ("applying sends a create request", "answers 409", "adopts the cluster")),
            "The recovery plan didn't describe token adoption after a create conflict.")
    run.apply("recover")
    after_recovery = len(run.rec.rows)
    run.check_state(uid)
    require(run.observe()["uid"] == uid, "The recovery changed the platform UID.")
    query = urllib.parse.urlencode({"id": run.name})
    clusters = run.api("GET", run.land.collection + "?" + query)["clusters"]
    matches = [row for row in clusters if row["id"] == run.name and row.get("state") != "deleted"]
    require([row["uid"] for row in matches] == [uid], "The platform didn't list exactly one cluster with the original UID.")
    statuses = [status for method, path, status in run.writes() if method == "POST" and path == run.land.collection]
    require(sum(200 <= status < 300 for status in statuses) == 1
            and all(200 <= status < 300 or status == 409 for status in statuses),
            f"Expected one accepted create and only conflicts after it, got {statuses}.")
    run.record(f"- Create response codes: {statuses}. The platform listed one cluster with the original UID.")
    run.adopt()
    run.destroy()
    require(not any(method == "POST" and path == run.land.collection for method, path, _ in run.writes(after_recovery)),
            "Terraform sent a create after recovery had adopted the cluster.")


def refused_version(run):
    run.configure()
    versions = run.api("GET", run.land.cluster_type + "/versions?status=available")["versions"]
    versions = sorted((v for v in versions if v["status"] == "available"), key=lambda v: v["version"])
    require(len(versions) >= 2, "Choose a cluster type with at least two available versions.")
    pin = run.land.cluster_type + "/versions/"
    current = pin + versions[-1]["versionId"]
    earlier = pin + versions[0]["versionId"]
    run.env["TF_VAR_cluster_type"] = current
    uid = run.create()
    require(run.observe()["clusterType"].endswith(current), "The platform didn't bind the newer version.")
    run.record(f"- Bound version: `{current}`. Configured version for teardown: `{earlier}`.")
    run.env["TF_VAR_cluster_type"] = earlier
    run.env["TF_VAR_adopt_only"] = "true"
    start = len(run.rec.rows)
    out, plan = run.plan("adopt")
    require("keeps the platform value for `cluster_type`" in " ".join(out.replace("│", " ").split()),
            "The adopt plan didn't warn that it kept the platform's cluster_type.")
    managed = changes(plan)
    require(len(managed) == 1 and managed[0]["change"]["actions"] == ["update"]
            and managed[0]["change"]["after"]["cluster_type"].endswith(current),
            "The adopt plan didn't retain the bound version in place.")
    run.apply("adopt")
    run.no_write(start)
    run.check_state(uid)
    require(run.observe()["clusterType"].endswith(current), "The adopt apply changed the bound version.")
    run.destroy()
    run.creates(1)


def reused_name(run):
    run.configure()
    original = run.create()
    run.api("DELETE", run.path, expected=(200, 202, 204))
    run.wait(None)
    replacement = run.seed(uuid.uuid4().hex)
    require(original != replacement, "The replacement didn't get a new UID.")
    run.env["TF_VAR_adopt_only"] = "true"
    start = len(run.rec.rows)
    out, _ = run.plan("adopt", want=1)
    require("different provenance" in out, "The delete flow didn't refuse the new cluster's provenance.")
    require(original in out and replacement in out, "The refresh didn't distinguish the two platform UIDs.")
    rows = run.state()
    require(not rows or len(rows) == 1 and rows[0][1]["attributes"]["uid"] == original,
            "The replacement UID reached Terraform state.")
    require(run.observe()["uid"] == replacement, "The delete flow didn't leave the replacement alone.")
    run.no_write(start)
    run.creates(2)
    run.record("- Destroy wasn't run because the adopt plan refused the replacement.")


def normal_delete(run):
    run.configure()
    uid = run.create()
    out, plan = run.adopt()
    require(actions(plan) == [["update"]] and "0 to add, 1 to change, 0 to destroy" in out
            and "adopt_only" in out, "The adopt plan didn't show only an in-place change to the managed cluster.")
    run.check_state(uid)
    run.destroy()
    run.creates(1)


def absent_delete(run):
    run.configure()
    _, plan = run.adopt()
    require(not changes(plan), "The absent cluster appeared in the adopt plan.")
    run.destroy(expected=0)
    run.require_gone()
    run.creates(0)


def wrong_provenance(run):
    for suffix, wrong in (("-missing", False), ("-wrong", True)):
        run.suffix = suffix
        run.configure()
        try:
            uid = run.seed(uuid.uuid4().hex if wrong else None)
            run.env["TF_VAR_adopt_only"] = "true"
            start = len(run.rec.rows)
            out, _ = run.plan("adopt", want=1)
            text = plan_text(out)
            why = "its create token differs" if wrong else "it carries no create token"
            require(why in text and "pass the original `create_token`" in text and "choose another `id`" in text,
                    "The refusal didn't name the provenance problem and the way out.")
            run.record(f"- Refusal: {why}. Pass the original `create_token` or choose another `id`.")
            require(not run.state(), "A refused plan wrote the cluster to state.")
            require(run.observe()["uid"] == uid, "The refused cluster changed UID.")
            run.no_write(start)
            run.verify_backend()
        finally:
            if run.cleanup_ready:
                run.cleanup()
    run.creates(2)


def migrate_address(run):
    run.configure(plain=True)
    uid = run.create(keyed=False)
    _, move = guide_blocks()
    run.config.write_text(module_config() + "\n" + move.replace('"ml-training"', json.dumps(run.name)) + "\n")
    run.env["TF_VAR_adopt_only"] = "true"
    start = len(run.rec.rows)
    out, plan = run.plan("adopt")
    addr = f'{CLUSTER}["{run.name}"]'
    managed = changes(plan)
    require(len(managed) == 1 and managed[0].get("previous_address") == CLUSTER
            and managed[0]["address"] == addr and managed[0]["change"]["actions"] in (["no-op"], ["update"])
            and (f"(moved from {CLUSTER})" in out or "has moved to" in out),
            "The plan didn't show a move without create, delete, or replacement.")
    run.apply("adopt")
    run.no_write(start)
    run.check_state(uid)
    require(run.observe()["uid"] == uid, "The address move changed the platform UID.")
    run.creates(1)
    run.destroy()


def delete_while_creating(run):
    row = timed_out_create(run, fake_display="fake-never-settles")
    require(row["state"] == "creating", "The cluster settled before the delete flow started.")
    start = len(run.rec.rows)
    run.adopt()
    run.check_state(row["uid"], "creating")
    require(run.observe()["state"] == "creating", "The cluster settled before the destroy plan.")
    require(not any(path == run.path + "/runtime/events" for _, path, _ in run.rec.rows[start:]),
            "The adopt apply polled the create operation.")
    run.destroy()
    run.creates(1)


def plan_text(out):
    return " ".join(out.replace("│", " ").split())


@contextmanager
def capacity_blocker(run):
    if run.land.mode != "live" or os.environ.get("PIPELINE_FAILED_CREATE_BLOCKER", "1") == "0":
        yield
        return
    name = run.name + "-b"
    path = run.land.collection + "/" + name
    token = uuid.uuid4().hex
    payload = {"id": name, "displayName": name, "clusterType": run.env["TF_VAR_cluster_type"],
               "nodePools": [{"id": pool, "nodeCount": value["node_count"]}
                             for pool, value in json.loads(run.env["TF_VAR_node_pool"]).items()],
               "tags": {TAG: token}}
    blocker = Blocker(run, name, path, token)
    run.api("GET", path, expected=(404,))
    try:
        answer = run.api("POST", run.land.collection, payload, (200, 201, 202))
        blocker.note(answer or {})
        blocker.wait_active()
        yield
    finally:
        with defer_termination():
            blocker.remove()


@contextmanager
def defer_termination():
    pending = []

    def remember(signum, _):
        if not pending:
            pending.append(signum)

    previous = {s: signal.signal(s, remember) for s in (signal.SIGINT, signal.SIGTERM)}
    try:
        yield
    finally:
        for signum, handler in previous.items():
            signal.signal(signum, handler)
    if pending:
        interrupted(pending[0], None)


READ_FLOOR = 5


class Blocker:
    def __init__(self, run, name, path, token):
        self.run, self.name, self.path, self.token = run, name, path, token
        self.uid, self.last = None, "not yet seen"
        self.visible = False
        self.last_absence = None

    def note(self, row):
        uid = row.get("uid")
        if uid and self.uid is None:
            self.uid = uid
            self.run.record(f"- Capacity blocker `{self.name}` UID: `{uid}`.")
        self.last = row.get("state") or self.last

    def read(self, timeout=45):
        row = self.run.api("GET", self.path, expected=(200, 404), timeout=timeout)
        if row is None:
            return None
        try:
            if (row.get("tags") or {}).get(TAG) != self.token:
                raise OwnershipFailure(f"The capacity blocker {self.name} no longer belongs to this run.")
            uid = row.get("uid")
            if not uid or (self.uid is not None and uid != self.uid):
                raise OwnershipFailure(f"The capacity blocker {self.name} has an unexpected or missing UID. No write was sent.")
        except OwnershipFailure as error:
            raise OwnershipFailure(f"{self.description()}: {error}") from error
        self.note(row)
        self.visible = True
        return row

    def description(self):
        return f"{self.name} (UID {self.uid or 'unknown'}, last state {self.last})"

    def wait_active(self):
        deadline = time.monotonic() + self.run.land.deadline
        while time.monotonic() < deadline:
            row = self.read(max(0.001, deadline - time.monotonic()))
            if row is not None:
                require(self.last != "failed", f"The live capacity blocker failed to create: {self.description()}.")
                if self.last == "active":
                    return
            time.sleep(1)
        raise Failure(f"The live capacity blocker didn't become active: {self.description()}.")

    def remove(self):
        deadline = time.monotonic() + self.run.land.deadline
        last_error = "none"
        confirmed_absent = False

        # A read started near the deadline still gets long enough to answer. A write never does.
        def budget(floor=0):
            return max(floor, deadline - time.monotonic())

        while time.monotonic() < deadline:
            confirmed_absent = False
            try:
                row = self.read(budget(READ_FLOOR))
                if row is None:
                    confirmed_absent = True
                    self.last_absence = time.monotonic()
                    if self.visible:
                        return
                else:
                    self.remove_observed(row, deadline)
            except OwnershipFailure as error:
                raise OwnershipFailure(f"{error} Last error: {last_error}.") from error
            except (Failure, urllib.error.URLError, OSError, TimeoutError,
                    http.client.HTTPException, ValueError) as error:
                # A failed read or uncertain write is settled by the next read.
                last_error = str(error)
                self.last_absence = None
            time.sleep(1)
        if not self.visible and self.last_absence is not None and deadline - self.last_absence <= 1:
            self.run.record(f"- Capacity blocker `{self.name}` stayed absent through the create reconciliation window.")
            return
        raise Failure(f"The live capacity blocker didn't reach 404: {self.description()}. Last error: {last_error}.")

    def remove_observed(self, row, deadline):
        execution = (row.get("operation") or {}).get("executionId")
        if self.last in ("creating", "updating") and execution:
            self.run.api("POST", self.path + "/cancel", {"executionId": execution}, (200, 202, 204, 404, 409),
                         deadline=deadline)
        elif self.last not in ("deleting", "deleted"):
            self.run.api("DELETE", self.path, expected=(200, 202, 204, 404, 409), deadline=deadline)


def require_no_manual_recovery(out):
    text = plan_text(out)
    require(not re.search(r"\bterraform (?:untaint|import|state (?:rm|mv|push|replace-provider))\b|-replace\b|\ballow_replace\b", text),
            "The failed-create flow advised manual state recovery.")


def fail_create(run, pool=None):
    if run.land.mode == "fake":
        run.rec.failed_create_fixtures = 0
        run.rec.fail_first_create = run.land.collection
    with (nullcontext() if pool else capacity_blocker(run)):
        out, _ = run.plan("fail")
        require_no_manual_recovery(out)
        out, _ = run.apply("fail", want=1)
        row = run.observe()
        uid = row["uid"]
        run.owned.add(uid)
        require(row["state"] == "failed", "The platform didn't settle the create as failed.")
        if run.land.mode == "live" and (pool or os.environ.get("PIPELINE_FAILED_CREATE_BLOCKER", "1") != "0"):
            require(row.get("stateReason") == "INSUFFICIENT_CAPACITY", "The create didn't fail for capacity.")
        errors = re.findall(r"Error: [^\n]+", out)
        require(errors == ["Error: Resource postcondition failed"] and POSTCONDITION in out
                and "Warning: The platform failed the cluster create" in out
                and row.get("stateReason") and row["stateReason"] in out,
                "The apply didn't warn with the platform reason and fail only on the active postcondition.")
        require_no_manual_recovery(out)
        run.check_state(uid, "failed")
        private = json.loads(base64.b64decode(run.state()[0][1]["private"]))
        if "failed_create" in private:
            run.record("- Failed-create mark: `" + private["failed_create"] + "`.")
        if run.land.mode == "fake":
            require(run.rec.failed_create_fixtures == 1, "The recorder didn't fail exactly the first create POST.")
        return uid


def retry_failed_create(run, uid, configuration):
    current = (run.config.read_bytes(), {key: value for key, value in run.env.items() if key.startswith("TF_VAR_")})
    require(current == configuration, "The failed create and its retry didn't use identical configuration and inputs.")
    start = len(run.rec.rows)
    out, plan = run.plan("replace")
    require(actions(plan) == [["delete", "create"]] and changes(plan)[0]["change"]["before"]["uid"] == uid,
            "The retry didn't plan to replace the failed UID.")
    require(uid in out and "after its create failed" in plan_text(out), "The retry didn't warn which UID it replaces.")
    run.record(f"- Replacement plan targets UID `{uid}`.")
    require_no_manual_recovery(out)
    run.no_write(start)
    out, _ = run.apply("replace")
    require_no_manual_recovery(out)
    writes = [(method, path) for method, path, _ in run.writes(start)]
    require(writes == [("DELETE", run.path), ("POST", run.land.collection)],
            "The replacement didn't delete the old cluster before creating a new one.")
    new = run.observe()
    require(new["uid"] != uid and new["state"] == "active", "The replacement didn't reach active with a new UID.")
    run.owned.add(new["uid"])
    run.check_state(new["uid"])
    return new["uid"]


def failed_create(run):
    pool = os.environ.get("PIPELINE_FAILED_CREATE_POOL") if run.land.mode == "live" else None
    variants = (("-d", False),) if pool else (("-d", False), ("-r", True))
    if pool:
        run.record("- Skipped replacement retry: a same-config live retry needs capacity to appear after the failure. "
                   "Making that happen for this pool would require holding most of the free machines.")
    for suffix, retry in variants:
        run.suffix = suffix
        run.record("\n### " + ("Replace the failed create, then destroy" if retry else "Adopt and destroy the failed create"))
        before = run.create_count()
        fixtures = run.fixture_creates
        run.configure()
        try:
            if pool:
                run.env["TF_VAR_node_pool"] = json.dumps(json.loads(pool))
            configuration = (run.config.read_bytes(), {key: value for key, value in run.env.items() if key.startswith("TF_VAR_")})
            uid = fail_create(run, pool)
            if retry:
                uid = retry_failed_create(run, uid, configuration)
            start = len(run.rec.rows)
            run.adopt()
            require(not any(path == run.path + "/runtime/events" for _, path, _ in run.rec.rows[start:]),
                    "Adopting a failed create waited on an operation.")
            run.check_state(uid, "active" if retry else "failed")
            require(run.observe()["uid"] == uid, "The adoption changed the platform UID.")
            run.destroy(uid=uid)
            run.api("GET", run.path, expected=(404,))
            count = run.create_count() - before - (run.fixture_creates - fixtures)
            require(count == (2 if retry else 1), f"The recorder saw {count} pipeline create requests.")
            run.record(f"- Pipeline create requests: {count}. No untaint, import command, or state edit ran.")
            run.verify_backend()
        finally:
            run.cleanup()


def uncertain_resume(run, scenario):
    run.configure()
    run.env["TF_VAR_display_name"] = "fake-never-settles" if scenario == "uid" else "readback"
    phase = "initial"
    reads = 0
    active_reads = 0

    def fixture(method, path, status, headers, data):
        nonlocal phase, reads, active_reads
        if method != "GET" or path != run.path or status != 200:
            return status, headers, data
        reads += 1
        if scenario == "uid" and phase == "initial" and reads == 1:
            return 403, headers, data
        if scenario == "state":
            if phase == "initial":
                row = json.loads(data)
                if row.get("state") == "active":
                    active_reads += 1
                    if active_reads == 2:
                        return 403, headers, data
            if phase == "hidden":
                row = json.loads(data)
                row.pop("state", None)
                return status, headers, json_body(row)
        if scenario == "uid" and phase == "resume":
            row = json.loads(data)
            row.pop("uid", None)
            return status, headers, json_body(row)
        return status, headers, data

    run.rec.response_fixture = fixture
    try:
        run.plan("uncertain")
        out, _ = run.apply("uncertain", want=1)
        require("Warning: Could not confirm the cluster after create" in out and POSTCONDITION in out,
                "The uncertain create didn't keep its UID and fail on the active postcondition.")
        row = run.observe()
        uid = row["uid"]
        run.owned.add(uid)
        run.check_state(uid, "creating" if scenario == "uid" else None)
        phase = "hidden" if scenario == "state" else "ready"
        out, plan = run.plan("resume")
        require(actions(plan) == [["update"]] and changes(plan)[0]["change"]["after_unknown"].get("state") is True,
                "The kept row didn't plan an in-place resume with unknown state.")
        phase = "resume" if scenario == "uid" else "hidden"
        start = len(run.rec.rows)
        out, _ = run.apply("resume", want=1)
        require("Nothing was written" in out and "Plan again" in out, "The saved resume didn't refuse unconfirmed readiness.")
        run.no_write(start)
        run.check_state(uid, "creating" if scenario == "uid" else None)
        run.rec.response_fixture = None
        if scenario == "state":
            run.plan("ready")
            run.apply("ready")
            run.check_state(uid)
        run.adopt()
        run.destroy(uid=uid)
        run.api("GET", run.path, expected=(404,))
        run.verify_backend()
    finally:
        run.rec.response_fixture = None
        run.cleanup()

def unconfirmed_identity(run, scenario):
    run.configure()
    run.env["TF_VAR_display_name"] = "fake-never-settles"
    phase, reads = "initial", 0

    def fixture(method, path, status, headers, data):
        nonlocal reads
        if method != "GET" or path != run.path or status != 200:
            return status, headers, data
        row = json.loads(data)
        if phase == "initial":
            reads += 1
            if reads == 1:
                return 403, headers, data
        if phase == "plan":
            if scenario == "drift":
                row["displayName"] = "out-of-band-change"
            else:
                row.pop("uid", None)
                if scenario == "refresh":
                    row["state"] = "active"
        if phase == "apply" and scenario == "refresh":
            row["state"] = "active"
        if phase == "apply" and scenario in ("resume", "drift"):
            row.update(state="active", uid="00000000-0000-4000-8000-000000000123")
        return status, headers, json_body(row)

    run.rec.response_fixture = fixture
    try:
        run.plan("identity-initial")
        out, _ = run.apply("identity-initial", want=1)
        require("Warning: Could not confirm the cluster after create" in out and POSTCONDITION in out,
                "The identity fixture didn't leave an unconfirmed kept create.")
        uid = run.observe()["uid"]
        run.owned.add(uid)
        run.check_state(uid, "creating")
        phase = "plan"
        start = len(run.rec.rows)
        out, plan = run.plan("identity-retry")
        require(actions(plan) == [["update"]], "The unconfirmed identity didn't plan an in-place resume.")
        if scenario == "refresh":
            require("didn't confirm which cluster answered" in plan_text(out),
                    "The refresh omitted its identity warning.")
        run.check_state(uid, "creating")
        phase = "apply"
        out, code = run.apply("identity-retry", want=(0, 1))
        if scenario == "refresh":
            require(code == 0, "A fresh confirmed read couldn't finish the saved resume.")
            run.check_state(uid)
        else:
            text = plan_text(out)
            require(code == 1 and "Nothing was written" in text and "Plan again" in text,
                    "The saved resume accepted an unconfirmed UID.")
            run.no_write(start)
            run.check_state(uid, "creating")
        if scenario == "drift":
            def ready(method, path, status, headers, data):
                if method == "GET" and path == run.path and status == 200:
                    row = json.loads(data)
                    row["state"] = "active"
                    data = json_body(row)
                return status, headers, data

            run.rec.response_fixture = ready
            run.env["TF_VAR_display_name"] = run.name
            before = len(run.rec.rows)
            run.plan("identity-reconciled")
            run.apply("identity-reconciled")
            require(any(method == "PATCH" for method, _, _ in run.writes(before)),
                    "Confirmed readiness didn't allow metadata reconciliation.")
            run.check_state(uid)
    finally:
        run.rec.response_fixture = None
        run.adopt()
        run.destroy(uid=uid)
        run.cleanup()


def destroy_absence(run, scenario):
    run.configure()
    run.env["TF_VAR_display_name"] = "fake-never-settles"
    run.env["TF_VAR_create_timeout"] = "1s"
    if scenario == "wait-404":
        run.config.write_text(run.config.read_text().replace(
            "adopt_only        = var.adopt_only", "adopt_only        = var.adopt_only\n  on_destroy_busy   = \"wait\""))
    run.plan("absence-initial")
    run.apply("absence-initial", want=1)
    uid = run.observe()["uid"]
    run.owned.add(uid)
    run.adopt()
    run.plan("absence-destroy", "-destroy")
    conflict, cancelled, injected = False, False, False
    injection_index = -1
    trace = []

    def fixture(method, path, status, headers, data):
        nonlocal conflict, cancelled, injected, injection_index
        if path not in (run.path, run.path + "/cancel"):
            return status, headers, data
        if method == "DELETE" and status == 409:
            conflict = True
        if method == "POST" and path.endswith("/cancel"):
            cancelled = True
        if method == "GET" and path == run.path and conflict and not injected:
            inject = scenario == "wait-404" or cancelled
            if inject:
                injected, injection_index = True, len(trace)
                if scenario == "replacement":
                    row = json.loads(data)
                    row.update(state="active", uid="00000000-0000-4000-8000-000000000123")
                    data = json_body(row)
                else:
                    status, data = 404, json_body({"error": {"code": 404, "reason": "NOT_FOUND", "message": "no such cluster"}})
        trace.append((method, path, status))
        return status, headers, data

    run.rec.response_fixture = fixture
    try:
        run.apply("absence-destroy")
        require(injected, "The destroy absence fixture never fired.")
        require(injection_index >= 0, "The destroy didn't read after the operation.")
        require(not any(method in ("DELETE", "POST") for method, _, _ in trace[injection_index + 1:]),
                "A destroy wrote after the held cluster was confirmed gone.")
        require(not run.state(), "Confirmed absence left the destroyed row in state.")
    finally:
        run.rec.response_fixture = None
        run.cleanup()


def delete_wait_identity(run):
    run.configure()
    run.plan("delete-wait-initial")
    run.apply("delete-wait-initial")
    uid = run.observe()["uid"]
    run.owned.add(uid)
    run.adopt()
    run.plan("delete-wait-destroy", "-destroy")
    deleted, injected = False, False
    later_reads = []

    def fixture(method, path, status, headers, data):
        nonlocal deleted, injected
        if path == run.path and method == "DELETE" and status in (200, 202, 204):
            deleted = True
        if deleted and path == run.path and method == "GET" and status == 200:
            injected = True
            row = json.loads(data)
            row.update(state="active", uid="00000000-0000-4000-8000-000000000123")
            data = json_body(row)
        if injected:
            later_reads.append((method, path))
        return status, headers, data

    run.rec.response_fixture = fixture
    try:
        run.apply("delete-wait-destroy")
        require(deleted and injected and not run.state(), "A different UID didn't prove the deleted cluster was gone.")
        require(not any(path.endswith("/runtime/events") for _, path in later_reads),
                "The delete poll read another cluster's operation log.")
    finally:
        run.rec.response_fixture = None
        run.cleanup()


def later_execution_first_observed(run):
    run.configure()
    upstream_active = False

    def fixture(method, path, status, headers, data):
        nonlocal upstream_active
        if (method, path, status) == ("POST", run.land.collection, 201):
            row = json.loads(data)
            (row.get("operation") or {}).pop("executionId", None)
            data = json_body(row)
        elif (method, path, status) == ("GET", run.path, 200):
            row = json.loads(data)
            operation = row.setdefault("operation", {})
            if row.get("state") == "creating":
                operation.pop("executionId", None)
            elif row.get("state") == "active":
                upstream_active = True
                row.update(state="failed", stateReason="RESERVATION_FAILED", stateMessage="injected later operation failed")
                operation.update(executionId="later-operation", status="failed", completedAt="2026-09-21T00:20:01Z")
            data = json_body(row)
        return status, headers, data

    run.rec.response_fixture = fixture
    try:
        run.plan("later-execution-initial")
        out, _ = run.apply("later-execution-initial", want=1)
        require(upstream_active and POSTCONDITION in out, "The later operation fixture didn't reach fake active first.")
        uid = run.observe()["uid"]
        run.owned.add(uid)
        run.check_state(uid, "failed")
        private = json.loads(base64.b64decode(run.state()[0][1]["private"]))
        require("failed_create" not in private, "A later operation supplied the create execution ID.")
        out, plan = run.plan("later-execution-retry")
        require(actions(plan) == [["update"]], "A later operation's failure planned replacement.")
        require_no_manual_recovery(out)
    finally:
        run.rec.response_fixture = None
        run.adopt()
        run.destroy(uid=uid)


def omitted_uid_create(run, adopt=False, only_readback=False):
    run.configure(plain=adopt)
    if adopt:
        run.seed(run.token)
        run.env["TF_VAR_adopt_only"] = "true"
    reads, omissions = 0, 0

    def fixture(method, path, status, headers, data):
        nonlocal reads, omissions
        if (method, path, status) == ("GET", run.path, 200):
            reads += 1
            if not adopt or reads >= (4 if only_readback else 2):
                omissions += 1
                row = json.loads(data)
                row.pop("uid", None)
                data = json_body(row)
        return status, headers, data

    try:
        run.plan("omitted-uid-initial")
        run.rec.response_fixture = fixture
        out, code = run.apply("omitted-uid-initial", want=(0, 1))
        rows = run.state()
        attrs = rows[0][1]["attributes"] if rows else {}
        untainted = bool(rows) and rows[0][1].get("status") != "tainted"
        require(omissions > 0, "The omitted-UID fixture never fired.")
        if not adopt:
            require(code == 1 and attrs.get("state") != "active" and untainted,
                    "An initial create accepted an omitted UID or left a tainted row.")
        elif only_readback:
            run.rec.response_fixture = None
            require(code == 0 and "Warning: Could not confirm the cluster after create" in out
                    and "Could not confirm the cluster's identity" in plan_text(out) and untainted
                    and attrs.get("uid") == run.observe()["uid"],
                    "An adopt readback without a UID didn't warn over the untainted held UID.")
            _, plan = run.plan("omitted-uid-adopt-again")
            require(actions(plan) in ([], [["update"]]),
                    "The adopt plan after a readback refusal didn't keep the cluster.")
        else:
            require(code == 1 and "Nothing was adopted. Plan again" in plan_text(out),
                    "An adopt lookup without a UID was accepted.")
    finally:
        run.rec.response_fixture = None
        run.cleanup()


def readback_identity(run, flavor):
    run.configure()
    seen_active, fired = False, False

    def fixture(method, path, status, headers, data):
        nonlocal seen_active, fired
        if (method, path, status) == ("GET", run.path, 200):
            row = json.loads(data)
            if row.get("state") == "active":
                if not seen_active:
                    seen_active = True
                    return status, headers, data
                fired = True
                row.update(state="failed", stateReason="RESERVATION_FAILED", stateMessage="fixture failure")
                if flavor == "other":
                    row["uid"] = "00000000-0000-4000-8000-000000000123"
                else:
                    row.pop("uid", None)
                data = json_body(row)
        return status, headers, data

    try:
        run.plan("readback-identity")
        run.rec.response_fixture = fixture
        out, _ = run.apply("readback-identity", want=1)
        run.rec.response_fixture = None
        errors = re.findall(r"Error: [^\n]+", out)
        require(fired and errors == ["Error: Resource postcondition failed"] and POSTCONDITION in out
                and "Warning: Could not confirm the cluster after create" in out
                and "Could not confirm the cluster's identity" in plan_text(out)
                and "The platform failed the cluster create" not in out,
                "The create readback didn't warn about another or a missing UID and fail only on the postcondition.")
        uid = run.observe()["uid"]
        run.owned.add(uid)
        _, row = run.state()[0]
        attrs = row["attributes"]
        require(row.get("status") != "tainted" and attrs["uid"] == uid and attrs["state"] != "failed",
                "The readback refusal tainted the row, lost the held UID or recorded a failure.")
        run.record(f"- State: UID `{uid}`, untainted, `{attrs['state']}`.")
        _, plan = run.plan("readback-identity-again")
        require(["delete", "create"] not in actions(plan),
                "The same-configuration plan after a readback refusal replaced the cluster.")
        run.record(f"- Same-configuration plan actions: {actions(plan)}.")
        run.adopt()
        run.destroy(uid=uid)
    finally:
        run.rec.response_fixture = None
        run.cleanup()


def failed_resume_identity(run, flavor):
    run.configure()
    run.env["TF_VAR_display_name"] = "fake-never-settles"
    phase, reads = "initial", 0
    patched = False
    wrong_uid = "00000000-0000-4000-8000-000000000123"

    def fixture(method, path, status, headers, data):
        nonlocal reads, patched
        if method == "PATCH" and path == run.path and 200 <= status < 300:
            patched = True
        if (method, path, status) != ("GET", run.path, 200):
            return status, headers, data
        reads += 1
        if phase == "initial" and reads == 1:
            return 403, headers, data
        row = json.loads(data)
        if flavor == "failed" and phase == "plan":
            row.update(state="failed", stateReason="RESERVATION_FAILED")
        if flavor in ("drift", "drift-failure") and not patched:
            row["displayName"] = "out-of-band-change"
        if phase == "apply":
            row["state"] = "active"
            if flavor in ("failed", "drift-failure"):
                row["uid"] = wrong_uid
        return status, headers, json_body(row)

    run.rec.response_fixture = fixture
    uid = None
    try:
        run.plan("resume-identity-initial")
        out, _ = run.apply("resume-identity-initial", want=1)
        require(POSTCONDITION in out, "The resume fixture didn't leave a kept create.")
        uid = run.observe()["uid"]
        run.check_state(uid, "creating")
        phase = "plan"
        _, plan = run.plan("resume-identity-retry")
        require(actions(plan) == [["update"]], "The identity retry didn't plan an update.")
        phase = "apply"
        start = len(run.rec.rows)
        out, code = run.apply("resume-identity-retry", want=(0, 1))
        writes = [method for method, _, _ in run.writes(start)]
        attrs = run.state()[0][1]["attributes"]
        if flavor == "drift":
            require(code == 0 and "PATCH" in writes and attrs["display_name"] == "fake-never-settles",
                    "Same-UID drift didn't send its metadata PATCH.")
        elif flavor == "drift-failure":
            require(code == 1 and not writes and attrs["display_name"] == "out-of-band-change",
                    "An identity refusal recorded planned metadata instead of observed metadata.")
        else:
            require(code == 1 and not writes and attrs["state"] != "active",
                    "A failed resume accepted another UID as readiness.")
    finally:
        run.rec.response_fixture = None
        run.cleanup()


def update_tag_identity(run):
    run.configure()
    run.config.write_text(run.config.read_text().replace(
        "  adopt_only        = var.adopt_only", "  adopt_only        = var.adopt_only\n  tags              = { owner = \"desired\" }"))
    uid = run.create()
    phase = "plan"
    wrong_uid = "00000000-0000-4000-8000-000000000123"

    def fixture(method, path, status, headers, data):
        if (method, path, status) == ("GET", run.path, 200):
            row = json.loads(data)
            if phase == "plan":
                row.setdefault("tags", {})["owner"] = "drifted"
            else:
                row["uid"] = wrong_uid
            data = json_body(row)
        return status, headers, data

    run.rec.response_fixture = fixture
    try:
        _, plan = run.plan("update-tag-identity")
        require(actions(plan) == [["update"]], "Tag drift didn't plan an update.")
        phase = "apply"
        start = len(run.rec.rows)
        out, code = run.apply("update-tag-identity", want=(0, 1))
        require(code == 1 and not run.writes(start) and "Nothing was written. Plan again" in plan_text(out),
                "Tag reconciliation wrote after another UID answered.")
        assert uid
    finally:
        run.rec.response_fixture = None
        run.cleanup()


def update_read_error(run):
    run.configure()
    uid = run.create()
    phase, gets, failing = "plan", 0, 0

    def fixture(method, path, status, headers, data):
        nonlocal gets
        if (method, path, status) == ("GET", run.path, 200):
            if phase == "apply":
                gets += 1
                if gets == failing:
                    return 403, headers, json_body({"error": {"code": 403, "message": "fixture: refused", "requestId": "req-fixture"}})
            row = json.loads(data)
            row["displayName"] = "out-of-band-change"
            data = json_body(row)
        return status, headers, data

    run.rec.response_fixture = fixture
    try:
        # Read 1 is the update preflight, and read 2 the poll after the PATCH.
        for failing in (1, 2):
            phase, gets = "plan", 0
            _, plan = run.plan(f"update-read-error-{failing}")
            require(actions(plan) == [["update"]], "Metadata drift didn't plan an update.")
            phase = "apply"
            out, _ = run.apply(f"update-read-error-{failing}", want=1)
            attrs = run.state()[0][1]["attributes"]
            require("Value Conversion Error" not in out and "always an error in the provider" not in out
                    and attrs["uid"] == uid and attrs["display_name"] == "out-of-band-change",
                    f"A 403 on update read {failing} didn't keep the observed row.")
            run.record(f"- Update read {failing} answered 403: state kept UID `{uid}` and the observed display name.")
    finally:
        run.rec.response_fixture = None
        run.cleanup()


def late_create_failure(run):
    run.configure()
    # The resumed wait must outlast the provisional failure window.
    run.env["TF_VAR_create_timeout"] = "3m"
    run.rec.fail_first_create = run.land.collection
    original_op = None
    phase, first_read = "initial", False

    def fixture(method, path, status, headers, data):
        nonlocal original_op, first_read
        if (method, path, status) == ("POST", run.land.collection, 201):
            original_op = json.loads(data)["operation"]["executionId"]
        if phase == "initial" and not first_read and (method, path, status) == ("GET", run.path, 200):
            first_read = True
            return 403, headers, data
        return status, headers, data

    run.rec.response_fixture = fixture
    uid = None
    try:
        run.plan("late-failure-initial")
        out, _ = run.apply("late-failure-initial", want=1)
        require(POSTCONDITION in out and original_op and first_read, "The late-failure fixture didn't keep its execution.")
        phase = "settle"
        for _ in range(20):
            row = run.observe()
            if row["state"] == "failed":
                break
            time.sleep(0.1)
        operation = row["operation"]
        require(row["state"] == "failed" and operation["status"] == "failed" and operation["executionId"] == original_op
                and operation.get("completedAt"), "The original create didn't settle failed.")
        uid = row["uid"]
        out, plan = run.plan("late-failure-wait")
        require(actions(plan) == [["update"]], "The first plan after the late failure didn't plan the in-place wait.")
        require_no_manual_recovery(out)
        out, _ = run.apply("late-failure-wait", want=1)
        require_no_manual_recovery(out)
        require("Warning: The platform failed the cluster create" in out and POSTCONDITION in out
                and re.findall(r"Error: [^\n]+", out) == ["Error: Resource postcondition failed"],
                "The wait apply didn't record the create's failure and fail only on the postcondition.")
        run.check_state(uid, "failed")
        start = len(run.rec.rows)
        out, plan = run.plan("late-failure-replace")
        require(actions(plan) == [["delete", "create"]] and changes(plan)[0]["change"]["before"]["uid"] == uid,
                "The plan after the recorded failure didn't replace the failed UID.")
        require_no_manual_recovery(out)
        out, _ = run.apply("late-failure-replace")
        require_no_manual_recovery(out)
        writes = [(method, path) for method, path, _ in run.writes(start)]
        require(writes == [("DELETE", run.path), ("POST", run.land.collection)],
                "The replacement didn't delete the failed cluster before creating a new one.")
        new = run.observe()
        run.owned.add(new["uid"])
        run.check_state(new["uid"])
        logs = "".join(log.read_text() for log in sorted(run.case_dir.glob("*.log")))
        require("Provider produced inconsistent result" not in logs, "A late-failure step returned an inconsistent result.")
    finally:
        run.rec.response_fixture = None
        run.cleanup()


def timeout_then_failed(run):
    run.configure()
    run.env["TF_VAR_display_name"] = "fake-create-fails"
    # Longer than the provisional failure window, which the resumed wait outlasts under it.
    run.env["TF_VAR_create_timeout"] = "2m20s"
    masked, execution = True, None

    def fixture(method, path, status, headers, data):
        nonlocal execution
        if (method, path, status) == ("POST", run.land.collection, 201):
            execution = json.loads(data)["operation"]["executionId"]
        if masked and (method, path, status) == ("GET", run.path, 200):
            row = json.loads(data)
            for key in ("stateReason", "stateMessage"):
                row.pop(key, None)
            row.update(state="creating", operation={"executionId": execution, "status": "running",
                                                    "startedAt": row.get("operation", {}).get("startedAt")})
            data = json_body(row)
        return status, headers, data

    run.rec.response_fixture = fixture
    try:
        run.plan("timeout-failed-initial")
        out, _ = run.apply("timeout-failed-initial", want=1)
        require("Warning: The cluster is still being created" in out and POSTCONDITION in out,
                "The masked create didn't time out while creating.")
        masked = False
        row = run.observe()
        uid = row["uid"]
        run.owned.add(uid)
        require(row["state"] == "failed" and row["operation"]["executionId"] == execution,
                "The platform didn't fail the create under its own execution.")
        run.check_state(uid, "creating")
        out, plan = run.plan("timeout-failed-wait")
        require(actions(plan) == [["update"]] and "the next plan replaces the cluster" in plan_text(out),
                "The first plan after the failure didn't plan the in-place wait that leads to replacement.")
        require_no_manual_recovery(out)
        out, _ = run.apply("timeout-failed-wait", want=1)
        require("Warning: The platform failed the cluster create" in out
                and re.findall(r"Error: [^\n]+", out) == ["Error: Resource postcondition failed"],
                "The wait apply didn't record the create's failure and fail only on the postcondition.")
        require_no_manual_recovery(out)
        run.check_state(uid, "failed")
        start = len(run.rec.rows)
        out, plan = run.plan("timeout-failed-replace")
        require(actions(plan) == [["delete", "create"]] and changes(plan)[0]["change"]["before"]["uid"] == uid,
                "The plan after the recorded failure didn't replace the failed UID.")
        require_no_manual_recovery(out)
        run.no_write(start)
        out, _ = run.apply("timeout-failed-replace", want=1)
        require_no_manual_recovery(out)
        writes = [(method, path) for method, path, _ in run.writes(start)]
        require(writes == [("DELETE", run.path), ("POST", run.land.collection)],
                "The replacement didn't delete the failed cluster before creating a new one.")
        new = run.observe()
        run.owned.add(new["uid"])
        require(new["uid"] != uid, "The replacement kept the failed UID.")
        run.adopt()
        run.destroy(uid=new["uid"])
    finally:
        run.rec.response_fixture = None
        run.cleanup()


def direct_cancel_absence(run):
    run.configure()
    run.env["TF_VAR_display_name"] = "fake-never-settles"
    run.env["TF_VAR_create_timeout"] = "1s"
    run.plan("direct-cancel-initial")
    run.apply("direct-cancel-initial", want=1)
    run.adopt()
    run.plan("direct-cancel-destroy", "-destroy")

    def fixture(method, path, status, headers, data):
        if (method, path) == ("POST", run.path + "/cancel"):
            return 404, headers, json_body({"error": {"code": 404, "reason": "NOT_FOUND", "message": "fixture: gone"}})
        return status, headers, data

    run.rec.response_fixture = fixture
    try:
        start = len(run.rec.rows)
        _, code = run.apply("direct-cancel-destroy", want=(0, 1))
        writes = [(method, status) for method, _, status in run.writes(start)]
        require(code == 0 and not run.state() and writes == [("DELETE", 409), ("POST", 404)],
                "Destroy wrote after a direct cancel 404.")
    finally:
        run.rec.response_fixture = None
        run.cleanup()


def resume_confirm_refusal(run, fault="uid"):
    run.configure()
    run.env["TF_VAR_display_name"] = "fake-never-settles"
    run.env["TF_VAR_create_timeout"] = "2s"
    phase, reads = "initial", 0

    def fixture(method, path, status, headers, data):
        nonlocal reads
        if phase == "initial" or (method, path, status) != ("GET", run.path, 200):
            return status, headers, data
        row = json.loads(data)
        row["displayName"] = "observed-out-of-band"
        if phase == "apply":
            # Read 1 is the preflight, 2 the poll, 3 the readback and 4 the confirm before the PATCH.
            reads += 1
            if reads >= 2:
                row["state"] = "active"
            if reads >= 4 and fault == "404":
                return 404, headers, json_body({"error": {"code": 404, "reason": "NOT_FOUND", "message": "fixture: gone"}})
            if reads >= 4:
                row["uid"] = "00000000-0000-4000-8000-000000000123"
        return status, headers, json_body(row)

    run.rec.response_fixture = fixture
    try:
        run.plan("resume-confirm-initial")
        run.apply("resume-confirm-initial", want=1)
        uid = run.observe()["uid"]
        run.owned.add(uid)
        phase = "plan"
        _, plan = run.plan("resume-confirm")
        require(actions(plan) == [["update"]], "The resume with metadata drift didn't plan an update.")
        phase = "apply"
        start = len(run.rec.rows)
        out, _ = run.apply("resume-confirm", want=1)
        run.no_write(start)
        _, row = run.state()[0]
        attrs = row["attributes"]
        refusal = "Could not confirm the cluster's identity" if fault == "404" else "update preflight returned UID"
        require(reads == 4 and refusal in plan_text(out) and row.get("status") != "tainted"
                and attrs["uid"] == uid and attrs["state"] == "active" and attrs["display_name"] == "observed-out-of-band",
                "The refused confirm after a resume didn't keep the settled readback.")
        run.record(f"- State after the refused confirm: UID `{uid}`, `active`, the observed display name.")
    finally:
        run.rec.response_fixture = None
        run.cleanup()


def short_timeout_late_failure(run, omit_execution=False):
    # A create timeout far shorter than the real two-minute failure window.
    run.configure()
    run.env["TF_VAR_create_timeout"] = "2s"
    run.rec.fail_first_create = run.land.collection
    masked, execution, polls = True, None, 0

    def fixture(method, path, status, headers, data):
        nonlocal execution, polls
        if (method, path, status) == ("POST", run.land.collection, 201):
            row = json.loads(data)
            execution = row["operation"]["executionId"]
            if omit_execution:
                row["operation"].pop("executionId")
                data = json_body(row)
        if masked and (method, path, status) == ("GET", run.path, 200):
            row = json.loads(data)
            for key in ("stateReason", "stateMessage"):
                row.pop(key, None)
            row.update(state="creating", operation={"executionId": execution, "status": "running",
                                                    "startedAt": row.get("operation", {}).get("startedAt")})
            polls += 1
            data = json_body(row)
        return status, headers, data

    def private():
        return json.loads(base64.b64decode(run.state()[0][1]["private"]))

    run.rec.response_fixture = fixture
    try:
        configuration = (run.config.read_bytes(), {k: v for k, v in run.env.items() if k.startswith("TF_VAR_")})
        run.plan("short-initial")
        out, _ = run.apply("short-initial", want=1)
        require(POSTCONDITION in out and "Warning: The cluster is still being created" in out and polls,
                "The masked create didn't time out while creating.")
        masked = False
        for _ in range(50):
            row = run.observe()
            if row["state"] == "failed":
                break
            time.sleep(0.1)
        uid = row["uid"]
        run.owned.add(uid)
        operation = row["operation"]
        require(row["state"] == "failed" and operation["executionId"] == execution and operation.get("completedAt"),
                "The platform didn't fail the create under its own execution.")
        pending = json.loads(base64.b64decode(private().get("pending_create") or "e30="))
        require(pending == {"uid": uid, "execution": execution},
                "The kept create didn't save the create execution it learned.")
        run.record(f"- Pending create: UID `{uid}`, execution `{execution}`.")
        completed = datetime.fromisoformat(operation["completedAt"]).timestamp()

        # Inside the window: the short timeout ends the wait, and nothing is recorded or deleted.
        start = len(run.rec.rows)
        out, plan = run.plan("short-inside")
        require(actions(plan) == [["update"]] and "the next plan replaces the cluster" in plan_text(out),
                "The plan inside the window didn't plan the in-place wait.")
        require_no_manual_recovery(out)
        out, _ = run.apply("short-inside", want=1)
        require(time.time() - completed < 120, "The window passed before the apply inside it.")
        require(re.findall(r"Error: [^\n]+", out)[0] == "Error: The platform failed the cluster create"
                and "Plan again with the same configuration" in plan_text(out),
                "The apply inside the window didn't say a same-configuration plan retries.")
        require_no_manual_recovery(out)
        run.no_write(start)
        run.check_state(uid, "failed")
        require("failed_create" not in private() and "pending_create" in private(),
                "The apply inside the window recorded a failure or dropped the pending create.")

        # Past the window: the next run records the failure without waiting.
        pause = completed + 120 + 2 - time.time()
        run.record(f"- Waited {pause:.1f} s for the failure window to pass.")
        time.sleep(max(0, pause))
        out, plan = run.plan("short-after")
        require(actions(plan) == [["update"]], "The plan past the window didn't plan the in-place update.")
        require_no_manual_recovery(out)
        started = time.monotonic()
        out, _ = run.apply("short-after", want=1)
        require(time.monotonic() - started < 60 and "Warning: The platform failed the cluster create" in out
                and re.findall(r"Error: [^\n]+", out) == ["Error: Resource postcondition failed"],
                "The apply past the window didn't record the failure at once.")
        require_no_manual_recovery(out)
        require("failed_create" in private(), "The apply past the window didn't record the failed create.")
        require(configuration == (run.config.read_bytes(), {k: v for k, v in run.env.items() if k.startswith("TF_VAR_")}),
                "The retries didn't use the original configuration and inputs.")

        start = len(run.rec.rows)
        out, plan = run.plan("short-replace")
        require(actions(plan) == [["delete", "create"]] and changes(plan)[0]["change"]["before"]["uid"] == uid,
                "The plan after the recorded failure didn't replace the failed UID.")
        require_no_manual_recovery(out)
        out, _ = run.apply("short-replace", want=(0, 1))
        require_no_manual_recovery(out)
        writes = [(method, path) for method, path, _ in run.writes(start)]
        require(writes == [("DELETE", run.path), ("POST", run.land.collection)],
                "The replacement didn't delete the failed cluster before creating a new one.")
        new = run.wait("active")
        run.owned.add(new["uid"])
        require(new["uid"] != uid, "The replacement kept the failed UID.")
        run.adopt()
        run.destroy(uid=new["uid"])
    finally:
        run.rec.response_fixture = None
        run.cleanup()


def unproven_first_uid(run):
    # The 201 names no UID, and the first poll answers another UID without the create token.
    run.configure()
    wrong, seen = "00000000-0000-4000-8000-000000000123", False

    def fixture(method, path, status, headers, data):
        nonlocal seen
        if (method, path, status) == ("POST", run.land.collection, 201):
            row = json.loads(data)
            del row["uid"]
            return status, headers, json_body(row)
        if (method, path, status) == ("GET", run.path, 200):
            seen = True
            row = json.loads(data)
            row.update(uid=wrong, state="active", tags={})
            return status, headers, json_body(row)
        return status, headers, data

    try:
        start = len(run.rec.rows)
        run.plan("unproven-uid")
        run.rec.response_fixture = fixture
        out, _ = run.apply("unproven-uid", want=1)
        run.rec.response_fixture = None
        original = run.observe()["uid"]
        run.owned.add(original)
        require(seen and not run.state() and "without this configuration's create token" in plan_text(out),
                "The first poll accepted another UID without the create token, or state kept a row.")
        require_no_manual_recovery(out)
        run.record("- State after the refusal: no managed instance.")
        out, plan = run.plan("unproven-uid-again")
        require(actions(plan) == [["create"]], "The same-configuration plan didn't plan to find the cluster again.")
        require_no_manual_recovery(out)
        run.apply("unproven-uid-again")
        posts = [status for method, path, status in run.writes(start) if (method, path) == ("POST", run.land.collection)]
        require(posts == [201, 409], f"The create and the token recovery sent {posts}, expected one create and one claim.")
        run.check_state(original)
        run.adopt()
        run.destroy(uid=original)
    finally:
        run.rec.response_fixture = None
        run.cleanup()


def resume_read_forbidden(run):
    run.configure()
    run.env["TF_VAR_display_name"] = "fake-never-settles"
    run.env["TF_VAR_create_timeout"] = "2s"
    phase, reads = "initial", 0

    def fixture(method, path, status, headers, data):
        nonlocal reads
        if phase == "apply" and (method, path, status) == ("GET", run.path, 200):
            # Read 1 is the preflight, which reads `creating`. Read 2 is the resume poll.
            reads += 1
            if reads == 2:
                return 403, headers, json_body({"error": {"code": 403, "reason": "PERMISSION_DENIED",
                                                          "message": "fixture: refused"}})
        return status, headers, data

    run.rec.response_fixture = fixture
    try:
        run.plan("resume-forbidden-initial")
        run.apply("resume-forbidden-initial", want=1)
        uid = run.observe()["uid"]
        run.owned.add(uid)
        phase = "plan"
        out, plan = run.plan("resume-forbidden")
        require(actions(plan) == [["update"]], "The kept create didn't plan the resume.")
        phase = "apply"
        start = len(run.rec.rows)
        applied, _ = run.apply("resume-forbidden", want=1)
        run.no_write(start)
        text = plan_text(applied)
        require(reads >= 2 and "Could not finish waiting for the cluster's create" in text and "403" in text
                and "create failed" not in text, "The 403 on the resume poll wasn't reported as a read error.")
        require_no_manual_recovery(out + "\n" + applied)
        run.check_state(uid, "creating")
    finally:
        run.rec.response_fixture = None
        run.cleanup()


def metadata_read_error_after_write(run):
    run.configure()
    uid = run.create()
    phase, gets = "plan", 0

    def fixture(method, path, status, headers, data):
        nonlocal gets
        if (method, path, status) != ("GET", run.path, 200):
            return status, headers, data
        if phase == "apply":
            # Read 1 is the preflight, 2 the confirm after the PATCH and 3 the poll.
            gets += 1
            if gets == 3:
                return 403, headers, json_body({"error": {"code": 403, "reason": "PERMISSION_DENIED",
                                                          "message": "fixture: refused"}})
        row = json.loads(data)
        if phase == "plan" or gets == 1:
            row["displayName"] = "observed-out-of-band"
        return status, headers, json_body(row)

    run.rec.response_fixture = fixture
    try:
        _, plan = run.plan("metadata-read-error")
        require(actions(plan) == [["update"]], "Metadata drift didn't plan an update.")
        phase = "apply"
        start = len(run.rec.rows)
        out, _ = run.apply("metadata-read-error", want=1)
        writes = [method for method, _, _ in run.writes(start)]
        require(gets == 3 and writes == ["PATCH"] and plan_text(out).count("The metadata update was sent") == 1,
                "The read error after the metadata write didn't say once what was sent.")
        run.record("- The read error after the PATCH says the metadata update was sent.")
        run.rec.response_fixture = None
        run.adopt()
        run.destroy(uid=uid)
    finally:
        run.rec.response_fixture = None
        run.cleanup()


def skewed_platform_clock(run, shift):
    # The platform's clock is `shift` seconds off the runner's: its completedAt
    # and its Date header both move. The create must still wait the whole window.
    run.configure()
    run.env["TF_VAR_create_timeout"] = "10m"
    run.rec.fail_first_create = run.land.collection
    first_failed = None

    def moved(stamp):
        return stamp + timedelta(seconds=shift)

    def fixture(method, path, status, headers, data):
        nonlocal first_failed
        headers = dict(headers.items())
        if "Date" in headers:
            headers["Date"] = format_datetime(moved(parsedate_to_datetime(headers["Date"])), usegmt=True)
        if (method, path, status) == ("GET", run.path, 200):
            row = json.loads(data)
            op = row.get("operation") or {}
            if row.get("state") == "failed" and op.get("completedAt"):
                first_failed = first_failed or time.monotonic()
                op["completedAt"] = moved(datetime.fromisoformat(op["completedAt"])).isoformat()
                data = json_body(row)
        return status, headers, data

    run.rec.response_fixture = fixture
    try:
        run.plan("skew-initial")
        out, _ = run.apply("skew-initial", want=1)
        failed_for = time.monotonic() - first_failed
        uid = run.observe()["uid"]
        run.owned.add(uid)
        require("Warning: The platform failed the cluster create" in out
                and re.findall(r"Error: [^\n]+", out) == ["Error: Resource postcondition failed"],
                "The skewed create didn't record its failure and fail only on the postcondition.")
        require(failed_for >= 115, f"The create recorded its failure after {failed_for:.1f}s of the 120s window.")
        run.check_state(uid, "failed")
        out, plan = run.plan("skew-replace")
        require(actions(plan) == [["delete", "create"]], "The plan after the recorded failure didn't replace it.")
        require_no_manual_recovery(out)
        run.record(f"- Platform clock {shift:+d}s: the create waited {failed_for:.1f}s of reads `failed`, then recorded the failure.")
    finally:
        run.rec.response_fixture = None
        run.cleanup()


def missing_completion(run):
    run.configure()
    run.env["TF_VAR_create_timeout"] = "2s"
    run.rec.fail_first_create = run.land.collection
    masked, execution = True, None

    def fixture(method, path, status, headers, data):
        nonlocal execution
        if (method, path, status) == ("POST", run.land.collection, 201):
            execution = json.loads(data)["operation"]["executionId"]
        if (method, path, status) == ("GET", run.path, 200):
            row = json.loads(data)
            if masked:
                row.update(state="creating", operation={"executionId": execution, "status": "running"})
            else:
                (row.get("operation") or {}).pop("completedAt", None)
            data = json_body(row)
        return status, headers, data

    def marks():
        return json.loads(base64.b64decode(run.state()[0][1]["private"]))

    run.rec.response_fixture = fixture
    try:
        run.plan("no-completion-initial")
        run.apply("no-completion-initial", want=1)
        masked = False
        for _ in range(50):
            row = run.observe()
            if row["state"] == "failed":
                break
            time.sleep(0.1)
        uid = row["uid"]
        run.owned.add(uid)
        require(row["state"] == "failed" and row["operation"]["executionId"] == execution
                and not row["operation"].get("completedAt"), "The fixture didn't fail the create without a completion time.")
        require("pending_create" in marks(), "The kept create didn't save its pending provenance.")
        out, plan = run.plan("no-completion-retry")
        require(actions(plan) == [["update"]] and "the next plan replaces the cluster" not in plan_text(out),
                "The plan without a completion time promised replacement.")
        applied, _ = run.apply("no-completion-retry", want=1)
        require("The next same-configuration plan replaces it" not in plan_text(applied)
                and "failed_create" not in marks() and "pending_create" in marks(),
                "The apply without a completion time promised or recorded a replacement, or dropped the pending create.")
        require_no_manual_recovery(out + "\n" + applied)
        _, plan = run.plan("no-completion-again")
        require(actions(plan) == [["update"]], "The plan without a completion time replaced the cluster.")
        run.record("- No completion time: no replacement promised, no mark, pending provenance kept.")
    finally:
        run.rec.response_fixture = None
        run.cleanup()


def failed_create_with_uncertain(run):
    failed_create(run)
    scenarios = [("-u", "uid", "Resume with a missing UID"), ("-n", "state", "Resume without lifecycle state")]
    scenarios += [("-i", "refresh", "Refresh with a missing UID"), ("-a", "resume", "Apply with a missing UID"),
                  ("-m", "drift", "Resume with remote metadata drift")]
    for suffix, scenario, title in scenarios:
        if run.land.mode == "live":
            run.record(f"- Skipped {title}: this scenario needs fake markers and response fixtures.")
            continue
        run.suffix = suffix
        run.record(f"\n### {title}")
        if scenario in ("refresh", "resume", "drift"):
            unconfirmed_identity(run, scenario)
        else:
            uncertain_resume(run, scenario)
    if run.land.mode == "fake":
        for suffix, scenario in (("-c", "cancel-404"), ("-w", "wait-404"), ("-x", "replacement")):
            run.suffix = suffix
            run.record(f"\n### Destroy after confirmed absence ({scenario})")
            destroy_absence(run, scenario)
        run.suffix = "-v"
        run.record("\n### Delete wait with a different UID")
        delete_wait_identity(run)
        run.suffix = "-e"
        run.record("\n### First execution observed on a later operation")
        later_execution_first_observed(run)
        for suffix, title, scenario in (
                ("-q", "Create with an omitted UID", lambda r: omitted_uid_create(r)),
                ("-j", "Adopt with omitted UIDs", lambda r: omitted_uid_create(r, adopt=True)),
                ("-f", "Failed resume with another UID", lambda r: failed_resume_identity(r, "failed")),
                ("-g", "Same-UID metadata drift", lambda r: failed_resume_identity(r, "drift")),
                ("-t", "Tag update with another UID", update_tag_identity),
                ("-l", "Kept create later fails", late_create_failure),
                ("-o", "Timed-out create later fails", timeout_then_failed),
                ("-s", "Update reads answering 403", update_read_error),
                ("-z", "Direct cancel response 404", direct_cancel_absence),
                ("-y", "Metadata drift with another UID", lambda r: failed_resume_identity(r, "drift-failure")),
                ("-k", "Adopt readback with an omitted UID", lambda r: omitted_uid_create(r, adopt=True, only_readback=True)),
                ("-p", "Create readback with another UID reading failed", lambda r: readback_identity(r, "other")),
                ("-b", "Create readback without a UID reading failed", lambda r: readback_identity(r, "missing")),
                ("-ha", "Refused confirm after a resume", resume_confirm_refusal),
                ("-hn", "Confirm answering 404 after a resume", lambda r: resume_confirm_refusal(r, "404")),
                ("-st", "Short create timeout, then the failure window passes", short_timeout_late_failure),
                ("-ep", "Create execution learned from a poll", lambda r: short_timeout_late_failure(r, omit_execution=True)),
                ("-nu", "First poll with another UID after a 201 without one", unproven_first_uid),
                ("-rf", "Resume poll answering 403", resume_read_forbidden),
                ("-mw", "Read error after a metadata write", metadata_read_error_after_write),
                ("-mc", "Create failure without a completion time", missing_completion),
                ("-cb", "Platform clock five minutes behind", lambda r: skewed_platform_clock(r, -300)),
                ("-ca", "Platform clock five minutes ahead", lambda r: skewed_platform_clock(r, 300))):
            run.suffix = suffix
            run.record(f"\n### {title}")
            scenario(run)


def unanswered_held_writes(run):
    # A write to a held cluster that the platform never acted on, answered with
    # a gateway timeout, a dropped connection or a plain 503, still finishes.
    if run.land.mode == "live":
        run.record("- Skipped: these scenarios need fake request fixtures.")
        return
    for suffix, method, answer, title in (
            ("-g", "DELETE", 504, "Destroy whose first DELETE gets a 504"),
            ("-d", "DELETE", "drop", "Destroy whose first DELETE loses its connection"),
            ("-u", "PATCH", 503, "Update whose first PATCH gets a plain 503")):
        run.suffix = suffix
        run.record(f"\n### {title}")
        run.configure()
        try:
            uid = run.create()
            answered = []

            def fixture(m, path, method=method, answer=answer, answered=answered):
                if m != method or path != run.path or answered:
                    return None
                answered.append(answer)
                if answer == "drop":
                    return answer
                return answer, {"Content-Type": "application/json"}, json_body(
                    {"error": {"code": answer, "reason": "UNAVAILABLE", "message": "fixture: no answer"}})

            if method == "PATCH":
                run.env["TF_VAR_display_name"] += "-renamed"
                _, plan = run.plan("rename")
                require(actions(plan) == [["update"]], "The rename didn't plan an in-place update.")
                run.rec.request_fixture = fixture
                start = len(run.rec.rows)
                run.apply("rename")
                run.rec.request_fixture = None
                require(run.observe()["displayName"] == run.env["TF_VAR_display_name"], "The rename didn't reach the platform.")
                run.check_state(uid)
                run.adopt()
                run.destroy(uid=uid)
            else:
                run.adopt()
                run.rec.request_fixture = fixture
                start = len(run.rec.rows)
                run.destroy(uid=uid)
            writes = [(m, status) for m, _, status in run.writes(start) if m == method]
            run.record(f"- {method} answers: {writes}.")
            require(answered and len(writes) >= 2, f"The {method} wasn't answered by the fixture and then sent again.")
        finally:
            run.rec.request_fixture = None
            run.cleanup()


def older_token(run):
    # A cluster made before its configuration set create_token carries another
    # token. The next apply writes the configured one, so a recovery in a new
    # state adopts it.
    run.configure()
    uid = run.create()
    old = uuid.uuid4().hex
    run.api("PATCH", run.path, {"tags": {TAG: old}}, (200, 202))
    require((run.observe().get("tags") or {}).get(TAG) == old, "The fixture didn't give the cluster another token.")
    run.record("- Fixture: the platform's tag holds another token, as a create without `create_token` leaves it.")
    out, plan = run.plan("retag")
    require(actions(plan) == [["update"]] and "create token tag will be written" in plan_text(out),
            "The configured token didn't plan an update that writes the tag.")
    start = len(run.rec.rows)
    run.apply("retag")
    patches = [status for method, _, status in run.writes(start) if method == "PATCH"]
    row = run.observe()
    require(row["uid"] == uid and (row.get("tags") or {}).get(TAG) == run.token,
            "The apply didn't write the configured token to the held cluster's tag.")
    run.record(f"- Tag write: PATCH answers {patches}. The tag holds the configured token.")
    _, plan = run.plan("settled")
    require(not actions(plan), "The plan after the tag write wasn't empty.")
    run.cli("state", "rm", f'{CLUSTER}["{run.name}"]')
    require(not run.state(), "State still held the cluster after state rm.")
    run.env["TF_VAR_adopt_only"] = "true"
    start = len(run.rec.rows)
    run.plan("recover")
    run.apply("recover")
    run.no_write(start)
    run.check_state(uid)
    run.destroy(uid=uid)


SCENARIOS = (lambda r: timeout_retry(r, True), lambda r: timeout_retry(r, False), lost_runner,
             refused_version, reused_name, normal_delete, absent_delete, wrong_provenance, migrate_address,
             delete_while_creating, failed_create_with_uncertain, unanswered_held_writes, older_token)


def run_case(land, work, tf, number, log):
    root = work / f"case-{number}"
    root.mkdir()
    run = Run(land, root, tf, number, log)
    run.record(f"\n## {number}. {CASES[number]}\n")
    with run.rec:
        try:
            SCENARIOS[number - 1](run)
            if number not in (8, 11):
                run.verify_backend()
        except Exception as error:
            if getattr(run, "cleanup_ready", False) and number != 8:
                try:
                    run.cleanup()
                except Exception as cleanup_error:
                    raise Failure(f"{error} Cleanup also failed: {cleanup_error}") from error
            raise
        finally:
            count = run.create_count()
            run.record(f"- Cluster create requests: {count} total, {run.fixture_creates} from fixture setup.")
        if getattr(run, "cleanup_ready", False) and number != 8:
            run.cleanup()


def interrupted(signum, _):
    raise SystemExit(128 + signum)


def main():
    signal.signal(signal.SIGTERM, interrupted)
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("mode", choices=("fake", "live"))
    parser.add_argument("work", type=Path)
    parser.add_argument("terraform")
    choices = f"1 to {max(CASES)}"
    parser.add_argument("cases", type=int, metavar="CASE", nargs="*", help=f"case numbers {choices}, default all")
    args = parser.parse_args()
    if set(args.cases) - CASES.keys() or len(args.cases) != len(set(args.cases)):
        parser.error(f"choose distinct case numbers from {choices}")
    land = Landscape(args.mode)
    failed = False
    report = args.work / "report.md"
    print(f"Evidence: {report}", flush=True)
    with report.open("w") as log:
        print(f"# Pipeline evidence\n\nHashiCorp Terraform 1.15.5. Target: {args.mode}.", file=log, flush=True)
        for number in args.cases or CASES:
            try:
                run_case(land, args.work, args.terraform, number, log)
            except (Failure, OSError, subprocess.TimeoutExpired, ValueError, KeyError) as error:
                failed = True
                print(f"- Result: FAIL. {error}", file=log, flush=True)
                print(f"Case {number}: FAIL. {error}", flush=True)
                if args.mode == "live":
                    break
            else:
                print("- Result: PASS.", file=log, flush=True)
                print(f"Case {number}: PASS", flush=True)
    return int(failed)


if __name__ == "__main__":
    raise SystemExit(main())
