import base64
import http.client
import json
import os
from pathlib import Path
import signal
import subprocess
import time
import unittest
from types import SimpleNamespace
from unittest.mock import patch
from urllib.error import URLError

from pipeline_check import (Blocker, Failure, POSTCONDITION, TAG, Run, capacity_blocker, failed_create, failed_create_with_uncertain,
                            interrupted, require_no_manual_recovery)


class BlockerRun:
    name = "pipeline-test"
    land = SimpleNamespace(mode="live", collection="/v1/clusters", deadline=6)
    env = {"TF_VAR_cluster_type": "/v1/type", "TF_VAR_node_pool": '{"pool":{"node_count":2}}'}
    path = land.collection + "/" + name + "-b"

    def __init__(self, scenario):
        self.scenario = scenario
        self.row = None
        self.calls, self.evidence, self.timeouts = [], [], []
        self.gets = 0

    def api(self, method, path, body=None, expected=(), timeout=45, deadline=None):
        self.calls.append((method, path))
        self.timeouts.append(timeout if deadline is None else deadline - time.monotonic())
        if method == "GET":
            self.gets += 1
            if self.gets == 3 and self.scenario == "cleanup-read-503":
                raise Failure("GET answered HTTP 503")
            if self.gets >= 3 and self.scenario == "cleanup-read-stuck":
                raise Failure("GET answered HTTP 503")
            if self.gets == 2 and self.scenario == "delayed":
                return None
            if self.gets == 3 and self.scenario == "signal":
                os.kill(os.getpid(), signal.SIGTERM)
            if self.gets == 3 and self.scenario == "replaced":
                self.row["uid"] = "another-uid"
            if self.gets == 3 and self.scenario == "wrong-token":
                self.row["tags"] = {}
            return self.row
        if (method, path) == ("POST", self.path + "/cancel"):
            assert body == {"executionId": "blocker-execution"}
            self.row["state"] = "failed"
            return None
        if method == "POST":
            assert path == self.land.collection and body["id"] == self.name + "-b"
            assert body["clusterType"] == "/v1/type" and body["nodePools"] == [{"id": "pool", "nodeCount": 2}]
            states = {"failed": "failed", "delayed": "failed", "no-execution": "creating", "retained": "creating", "cancel": "creating"}
            self.row = {"state": states.get(self.scenario, "active"), "uid": "blocker-uid", "tags": body["tags"]}
            if self.scenario == "cancel":
                self.row["operation"] = {"executionId": "blocker-execution"}
            if self.scenario in ("delayed", "not-created"):
                if self.scenario == "not-created":
                    self.row = None
                raise Failure("POST answered HTTP 504")
            return dict(self.row)
        assert (method, path) == ("DELETE", self.path)
        if self.scenario == "uncertain-delete" and not any(call == ("DELETE", self.path) for call in self.calls[:-1]):
            raise Failure("DELETE connection failed after the request")
        if self.scenario != "retained":
            self.row = None
        return None

    def record(self, message):
        self.evidence.append(message)


class BlockerTests(unittest.TestCase):
    def setUp(self):
        now = [0.0]
        for cm in (patch.dict(os.environ, {"PIPELINE_FAILED_CREATE_BLOCKER": "1"}),
                   patch("pipeline_check.time.monotonic", lambda: now[0]),
                   patch("pipeline_check.time.sleep", lambda seconds: now.__setitem__(0, now[0] + seconds))):
            cm.start()
            self.addCleanup(cm.stop)
        old = signal.signal(signal.SIGTERM, interrupted)
        self.addCleanup(signal.signal, signal.SIGTERM, old)

    def assert_removed(self, run):
        self.assertIsNone(run.row)
        self.assertIn(("DELETE", run.path), run.calls)
        self.assertTrue(any("blocker-uid" in line for line in run.evidence), run.evidence)

    def test_failed_blocker_removed(self):
        run = BlockerRun("failed")
        with self.assertRaisesRegex(Failure, "failed to create"), capacity_blocker(run):
            self.fail("a failed blocker began the capacity case")
        self.assert_removed(run)

    def test_cleanup_survives_second_signal(self):
        run = BlockerRun("signal")
        with self.assertRaises(SystemExit) as stopped, capacity_blocker(run):
            os.kill(os.getpid(), signal.SIGTERM)
        self.assertEqual(stopped.exception.code, 143)
        self.assert_removed(run)

    def test_uncertain_post_with_delayed_visibility(self):
        run = BlockerRun("delayed")
        with self.assertRaisesRegex(Failure, "504"), capacity_blocker(run):
            self.fail("the POST didn't return success")
        self.assertGreaterEqual(run.gets, 4)
        self.assert_removed(run)

    def test_uncertain_post_without_creation_waits_before_absence(self):
        run = BlockerRun("not-created")
        with self.assertRaisesRegex(Failure, "504"), capacity_blocker(run):
            self.fail("the POST didn't return success")
        self.assertGreater(run.gets, 2)
        self.assertNotIn(("DELETE", run.path), run.calls)

    def test_creating_without_execution_deleted(self):
        run = BlockerRun("no-execution")
        with self.assertRaisesRegex(Failure, "become active"), capacity_blocker(run):
            self.fail("the blocker never became active")
        self.assert_removed(run)

    def test_retained_blocker_reports_id_and_last_state(self):
        run = BlockerRun("retained")
        with self.assertRaisesRegex(Failure, "pipeline-test-b.*creating"), capacity_blocker(run):
            self.fail("the blocker never became active")
        self.assertIn(("DELETE", run.path), run.calls)

    def test_cleanup_retries_first_get_503(self):
        run = BlockerRun("cleanup-read-503")
        with capacity_blocker(run):
            pass
        self.assert_removed(run)
        self.assertEqual(run.gets, 5)

    def test_cleanup_reads_after_uncertain_delete(self):
        run = BlockerRun("uncertain-delete")
        with capacity_blocker(run):
            pass
        self.assert_removed(run)
        delete = run.calls.index(("DELETE", run.path))
        self.assertEqual(run.calls[delete + 1], ("GET", run.path))

    def test_cleanup_final_error_names_identity_and_last_error(self):
        run = BlockerRun("cleanup-read-stuck")
        with self.assertRaisesRegex(Failure, "pipeline-test-b.*blocker-uid.*active.*HTTP 503"), capacity_blocker(run):
            pass
        self.assertNotIn(("DELETE", run.path), run.calls)

    def test_cleanup_refuses_reused_id_with_same_token(self):
        run = BlockerRun("replaced")
        with self.assertRaisesRegex(Failure, "UID"), capacity_blocker(run):
            pass
        self.assertNotIn(("DELETE", run.path), run.calls)
        self.assertEqual(run.row["uid"], "another-uid")

    def test_cleanup_refuses_wrong_token(self):
        run = BlockerRun("wrong-token")
        with self.assertRaisesRegex(Failure, "no longer belongs"), capacity_blocker(run):
            pass
        self.assertNotIn(("DELETE", run.path), run.calls)

    def test_cleanup_cancels_known_execution_before_delete(self):
        run = BlockerRun("cancel")
        with self.assertRaisesRegex(Failure, "become active"), capacity_blocker(run):
            self.fail("the blocker never became active")
        self.assert_removed(run)
        self.assertEqual(run.calls[-5:], [("GET", run.path), ("POST", run.path + "/cancel"),
                                         ("GET", run.path), ("DELETE", run.path), ("GET", run.path)])

    def test_transport_failures_retry_cleanup(self):
        for error in (URLError("connection reset"), OSError("socket closed"), TimeoutError("deadline")):
            with self.subTest(error=type(error).__name__):
                run = BlockerRun("active")
                actual = run.api
                pending = False

                def api(method, path, *args, **kwargs):
                    nonlocal pending
                    if method == "GET" and pending:
                        pending = False
                        raise error
                    return actual(method, path, *args, **kwargs)

                run.api = api
                with capacity_blocker(run):
                    pending = True
                self.assert_removed(run)

    def test_outage_after_initial_404_reports_uncertain_creation(self):
        run = BlockerRun("delayed")
        actual = run.api

        def api(method, path, *args, **kwargs):
            if method == "GET" and run.gets >= 2:
                raise Failure("GET answered HTTP 503")
            return actual(method, path, *args, **kwargs)

        run.api = api
        with self.assertRaisesRegex(Failure, "pipeline-test-b.*UID unknown.*last state not yet seen.*503"), capacity_blocker(run):
            self.fail("the uncertain POST succeeded")
        self.assertFalse(any("stayed absent" in line for line in run.evidence))

    def test_protocol_and_json_failures_retry_cleanup(self):
        for error in (http.client.IncompleteRead(b"{"), http.client.BadStatusLine("bad"), ValueError("not JSON")):
            with self.subTest(error=type(error).__name__):
                run = BlockerRun("active")
                actual = run.api
                pending = False

                def api(method, path, *args, **kwargs):
                    nonlocal pending
                    if method == "GET" and pending:
                        pending = False
                        raise error
                    return actual(method, path, *args, **kwargs)

                run.api = api
                with capacity_blocker(run):
                    pending = True
                self.assert_removed(run)

    def test_post_uid_with_terminal_absence_succeeds(self):
        run = SimpleNamespace(land=SimpleNamespace(deadline=6), api=lambda *args, **kwargs: None, record=lambda _: None)
        blocker = Blocker(run, "pipeline-test-b", "/v1/clusters/pipeline-test-b", "token")
        blocker.note({"uid": "recorded-uid", "state": "creating"})
        blocker.remove()
        self.assertGreaterEqual(blocker.last_absence, 5)

    def test_ownership_refusal_has_full_context(self):
        run = BlockerRun("wrong-token")
        with self.assertRaisesRegex(Failure, "pipeline-test-b.*blocker-uid.*active.*no longer belongs.*Last error: none"), \
                capacity_blocker(run):
            pass
        self.assertNotIn(("DELETE", run.path), run.calls)

    def test_only_a_404_confirms_absence(self):
        # Exercises the real Run.api and Blocker.remove with a stubbed transport.
        for body in (b"", b"null", b"[]"):
            with self.subTest(body=body):
                log = []
                run = SimpleNamespace(rec=SimpleNamespace(endpoint="http://127.0.0.1:1"), record=log.append,
                                      land=SimpleNamespace(credentials=lambda *a, **kw: {}, collection="/v1/clusters", deadline=6))
                run.api = lambda *a, run=run, **kw: Run.api(run, *a, **kw)
                blocker = Blocker(run, "pipeline-test-b", "/v1/clusters/pipeline-test-b", "token")
                blocker.note({"uid": "posted-uid", "state": "creating"})
                with patch("pipeline_check.request", return_value=(200, {}, body)), \
                        self.assertRaisesRegex(Failure, "didn't reach 404.*without a JSON object"):
                    blocker.remove()
                self.assertFalse(any("stayed absent" in line for line in log), log)

    def test_spent_budget_sends_no_write(self):
        # The mint spends the whole budget, and the last read's floor never reaches a write.
        clock, calls = [0.0], []

        def credentials(_, timeout):
            clock[0] += timeout
            return {}

        def request(url, method, body, headers, timeout):
            calls.append((method, timeout))
            return 204, {}, b""

        run = SimpleNamespace(rec=SimpleNamespace(endpoint="http://127.0.0.1:1"), record=lambda _: None,
                              land=SimpleNamespace(credentials=credentials, collection="/v1/clusters", deadline=2))
        run.api = lambda *a, **kw: Run.api(run, *a, **kw)
        blocker = Blocker(run, "pipeline-test-b", "/v1/clusters/pipeline-test-b", "token")
        with patch("pipeline_check.request", request), patch("pipeline_check.time.monotonic", lambda: clock[0]):
            with self.assertRaises(TimeoutError):
                blocker.remove_observed({"uid": "held-uid", "state": "active", "tags": {TAG: "token"}}, deadline=2)
            self.assertEqual(calls, [])
            reads = []

            def api(method, path, *args, **kwargs):
                reads.append((method, kwargs))
                clock[0] += 3
                if method == "GET":
                    return {"uid": "held-uid", "state": "active", "tags": {TAG: "token"}}
                return Run.api(run, method, path, *args, **kwargs)

            run.api = api
            clock[0] = 0.0
            with self.assertRaisesRegex(Failure, "didn't reach 404"):
                blocker.remove()
        self.assertEqual(calls, [], reads)
        self.assertTrue(all(kwargs["deadline"] <= clock[0] for method, kwargs in reads if method != "GET"), reads)

    def test_a_dispatch_delay_sends_no_write_past_the_deadline(self):
        # remove() hands a write its absolute deadline, so a delay before Run.api starts doesn't move it.
        now, writes, mints = [0.0], [], []
        run = SimpleNamespace(rec=SimpleNamespace(endpoint="http://127.0.0.1:1"), record=lambda _: None,
                              land=SimpleNamespace(credentials=lambda *a, **kw: mints.append(now[0]) or {},
                                                   collection="/v1/clusters", deadline=2))
        blocker = Blocker(run, "pipeline-test-b", "/v1/clusters/pipeline-test-b", "token")

        def api(method, path, *args, **kwargs):
            if method == "GET":
                now[0] = 1.9
                return {"uid": "held-uid", "state": "active", "tags": {TAG: "token"}}
            now[0] = 2.1
            return Run.api(run, method, path, *args, **kwargs)

        def request(url, method, body, headers, timeout):
            writes.append((method, now[0]))
            return 204, {}, b""

        run.api = api
        with patch("pipeline_check.request", request), patch("pipeline_check.time.monotonic", lambda: now[0]), \
                patch("pipeline_check.time.sleep", lambda n: now.__setitem__(0, now[0] + n)), \
                self.assertRaisesRegex(Failure, "didn't reach 404"):
            blocker.remove()
        self.assertEqual((writes, mints), ([], []))

    def test_api_recomputes_budget_after_credentials(self):
        calls = []

        def credentials(_, timeout):
            self.assertEqual(timeout, 6)
            time_sleep(5.5)
            return {}

        def request(*args, timeout):
            calls.append(timeout)
            return 404, {}, b""

        clock = [0.0]

        def time_sleep(seconds):
            clock[0] += seconds

        run = SimpleNamespace(rec=SimpleNamespace(endpoint="http://127.0.0.1:1"),
                              land=SimpleNamespace(credentials=credentials, collection="/v1/clusters"), record=lambda _: None)
        with patch("pipeline_check.request", request), patch("pipeline_check.time.monotonic", lambda: clock[0]):
            self.assertIsNone(Run.api(run, "GET", "/v1/clusters/test-blocker", expected=(404,), timeout=6))
        self.assertLessEqual(calls[0], 0.5)

    def test_cleanup_requests_use_remaining_time(self):
        run = BlockerRun("active")
        with capacity_blocker(run):
            run.timeouts = []
        bounded = run.timeouts
        self.assertGreaterEqual(len(bounded), 2, run.timeouts)
        self.assertTrue(all(0 < timeout < 45 for timeout in bounded), bounded)
        self.assertEqual(bounded, sorted(bounded, reverse=True))

    def test_absent_blocker_survives_reads_slower_than_the_last_budget(self):
        # Every read answers 404 after its latency, or times out when its budget is shorter.
        for start in (0.0, 0.25, 0.5, 0.75):
            for latency in (0.05, 0.3):
                with self.subTest(start=start, latency=latency):
                    clock = [start]

                    def api(method, path, expected=(), timeout=45, latency=latency, clock=clock):
                        if latency > timeout:
                            clock[0] += timeout
                            raise TimeoutError("timed out")
                        clock[0] += latency
                        return None

                    run = SimpleNamespace(land=SimpleNamespace(deadline=30), api=api, record=lambda _: None)
                    with patch("pipeline_check.time.monotonic", lambda clock=clock: clock[0]), \
                            patch("pipeline_check.time.sleep", lambda seconds, clock=clock: clock.__setitem__(0, clock[0] + seconds)):
                        blocker = Blocker(run, "pipeline-test-b", "/v1/clusters/pipeline-test-b", "token")
                        blocker.note({"uid": "posted-uid", "state": "creating"})
                        blocker.remove()

    def test_disabled_blocker_never_calls_api(self):
        run = BlockerRun("disabled")
        with patch.dict(os.environ, {"PIPELINE_FAILED_CREATE_BLOCKER": "0"}), capacity_blocker(run):
            pass
        self.assertEqual(run.calls, [])


class RunnerSignalTests(unittest.TestCase):
    def test_shell_forwards_only_the_first_signal(self):
        wrapper = Path("scripts/pipeline-check.sh").read_text()
        stop = wrapper.split("\nstop_runner() {", 1)[1].split("\ntrap cleanup EXIT", 1)[0]
        script = '''set -euo pipefail
kill() { printf 'forwarded\\n'; builtin kill "$@"; }
stop_runner() {''' + stop + '''
trap 'stop_runner 143' TERM
bash -c 'trap "echo cleaning; sleep 0.2; echo cleaned; exit 0" TERM; echo ready; while :; do sleep 0.05; done' &
runner_pid=$!
wait "$runner_pid"
'''
        with subprocess.Popen(["bash", "-c", script], stdout=subprocess.PIPE, text=True, start_new_session=True) as runner:
            try:
                self.assertEqual(runner.stdout.readline().strip(), "ready")
                runner.send_signal(signal.SIGTERM)
                self.assertEqual(runner.stdout.readline().strip(), "forwarded")
                self.assertEqual(runner.stdout.readline().strip(), "cleaning")
                runner.send_signal(signal.SIGTERM)
                out, _ = runner.communicate(timeout=5)
                self.assertEqual(runner.returncode, 143)
                self.assertEqual(out.splitlines(), ["cleaned"])
            finally:
                if runner.poll() is None:
                    os.killpg(runner.pid, signal.SIGKILL)


class FailedRun:
    name = "test"
    path = "/v1/clusters/test"
    land = SimpleNamespace(mode="fake", collection="/v1/clusters")
    fixture_creates = 0
    adopt, destroy, require_gone = Run.adopt, Run.destroy, Run.require_gone
    no_write, create_count = Run.no_write, Run.create_count

    def __init__(self, fault="", live=False):
        self.fault = fault
        if live:
            self.land = SimpleNamespace(mode="live", collection="/v1/clusters")
        self.evidence = []
        self.rec = SimpleNamespace(rows=[], fail_first_create=False, failed_create_fixtures=0, response_fixture=None)
        self.env = {}
        self.config = SimpleNamespace(read_bytes=lambda: b"identical module")
        self.owned = set()
        self.destroyed = []
        self.adopted = []

    def record(self, message):
        self.evidence.append(message)

    def configure(self):
        self.uid = None
        self.env["TF_VAR_adopt_only"] = "false"

    def output(self, stage, text):
        if self.fault == stage:
            return text + "\nWarning: Run `terraform untaint` before continuing."
        return text

    def plan(self, label, *args):
        assert args == (("-destroy",) if label == "destroy" else ())
        expected = {"fail": ["create"], "replace": ["delete", "create"], "adopt": ["update"], "destroy": ["delete"]}
        action = ["delete", "create"] if label == "adopt" and self.fault == "adopt-replaces" else expected[label]
        plan = {"resource_changes": [{"mode": "managed", "change": {"actions": action, "before": {"uid": self.uid}}}]}
        if label == "adopt":
            assert self.env["TF_VAR_adopt_only"] == "true"
        return self.output(label + "-plan", f"after its create failed: {self.uid}"), plan

    def apply(self, label, want=0):
        if label == "fail":
            return self.apply_failure(want)
        if label == "replace":
            writes = [("DELETE", self.path, 204), ("POST", self.land.collection, 201)]
            self.rec.rows.extend(reversed(writes) if self.fault == "write-order" else writes)
            self.uid = "new"
        elif label == "adopt":
            self.adopted.append(self.uid)
        elif label == "destroy":
            self.destroyed.append(self.uid)
            self.rec.rows.append(("DELETE", self.path, 204))
            self.uid = None
        return self.output(label + "-apply", ""), 0

    def apply_failure(self, want):
        assert want == 1
        if self.land.mode == "live":
            assert not self.rec.fail_first_create and self.rec.response_fixture is None
        else:
            assert self.rec.fail_first_create
            self.rec.fail_first_create = False
            self.rec.failed_create_fixtures += 1
        self.rec.rows.append(("POST", self.land.collection, 201))
        if self.fault == "changed-input":
            self.env["TF_VAR_display_name"] = self.env.get("TF_VAR_display_name", "changed") + "-again"
        self.uid = "old"
        expected = "INSUFFICIENT_CAPACITY" if self.land.mode == "live" else "RESERVATION_FAILED"
        reason = "WRONG_REASON" if self.fault == "wrong-reason" else expected
        error = "Error: Something else failed" if self.fault == "no-postcondition" else "Error: Resource postcondition failed"
        out = f"{error}\n{POSTCONDITION}\nWarning: The platform failed the cluster create\n{reason}"
        return self.output("fail-apply", out), 1

    def writes(self, start=0):
        return self.rec.rows[start:]

    def state(self):
        empty = base64.b64encode(b"{}").decode()
        return [(None, {"private": empty})] if self.uid else []

    def check_state(self, uid, state="active"):
        assert uid == self.uid and state == ("active" if uid == "new" else "failed")

    def observe(self):
        assert self.uid is not None
        reason = "INSUFFICIENT_CAPACITY" if self.land.mode == "live" else "RESERVATION_FAILED"
        return {"uid": self.uid, "state": "failed" if self.uid == "old" else "active", "stateReason": reason}

    def read(self):
        return {"uid": "survivor"} if self.fault == "not-gone" and self.destroyed else None

    def api(self, method, path, expected):
        assert (method, path, expected) == ("GET", self.path, (404,))

    def verify_backend(self):
        pass

    def cleanup(self):
        pass


class FailedCreateTests(unittest.TestCase):
    def test_case11_has_no_completion_fallback(self):
        import pipeline_check
        self.assertFalse(hasattr(pipeline_check, "complete_failed_operation"))

    def test_live_pool_needs_no_blocker_or_retry(self):
        pool = '{"gpu-workers":{"node_count":8}}'
        run = FailedRun(live=True)
        with patch.dict(os.environ, {"PIPELINE_FAILED_CREATE_POOL": pool}), \
                patch("pipeline_check.capacity_blocker", side_effect=AssertionError("created a blocker")):
            failed_create(run)
        self.assertEqual(run.adopted, ["old"])
        self.assertEqual(run.destroyed, ["old"])
        self.assertEqual(run.create_count(), 1)
        self.assertEqual(json.loads(run.env["TF_VAR_node_pool"]), json.loads(pool))
        self.assertTrue(any("Skipped replacement retry" in line for line in run.evidence), run.evidence)

    def test_live_uncertain_resume_never_runs(self):
        run = FailedRun(live=True)
        with patch("pipeline_check.failed_create"), \
                patch("pipeline_check.uncertain_resume", side_effect=AssertionError("ran a live uncertain resume")):
            failed_create_with_uncertain(run)
        skips = [line for line in run.evidence if line.startswith("- Skipped ")]
        self.assertEqual(len(skips), 5, run.evidence)
        self.assertTrue(all("fake markers and response fixtures" in line for line in skips), skips)

    def test_case11(self):
        run = FailedRun()
        failed_create(run)
        self.assertEqual(run.adopted, ["old", "new"])
        self.assertEqual(run.destroyed, ["old", "new"])
        self.assertEqual(run.create_count(), 3)
        self.assertNotIn("TF_VAR_display_name", run.env)

    def test_case11_requires_identical_retry_inputs(self):
        with self.assertRaisesRegex(Failure, "identical configuration and inputs"):
            failed_create(FailedRun("changed-input"))

    def test_case11_rejects_bad_evidence(self):
        for fault, error in (("adopt-replaces", "adopt plan didn't keep"),
                             ("no-postcondition", "warn with the platform reason and fail only"),
                             ("wrong-reason", "warn with the platform reason and fail only"),
                             ("write-order", "didn't delete the old cluster before creating"),
                             ("not-gone", "API still has a cluster")):
            with self.subTest(fault=fault):
                run = FailedRun(fault)
                with self.assertRaisesRegex(Failure, error):
                    failed_create(run)
                if fault == "adopt-replaces":
                    self.assertFalse(run.adopted or run.destroyed)

    def test_case11_rejects_manual_recovery_advice(self):
        for command in ("fail", "adopt", "replace", "destroy"):
            for stage in ("plan", "apply"):
                with self.subTest(command=command, stage=stage):
                    with self.assertRaisesRegex(Failure, "advised manual state recovery"):
                        failed_create(FailedRun(command + "-" + stage))

    def test_manual_recovery_includes_replace_advice(self):
        for text in ("run `terraform apply\n-replace=<address>`", "set `allow_replace = true` on this resource"):
            with self.subTest(text=text):
                with self.assertRaisesRegex(Failure, "advised manual state recovery"):
                    require_no_manual_recovery(text)
        require_no_manual_recovery("-/+ destroy and then create replacement\n# must be replaced")


if __name__ == "__main__":
    unittest.main()
