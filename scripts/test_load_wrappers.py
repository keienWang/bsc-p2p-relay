# SPDX-License-Identifier: GPL-3.0-or-later
import os
from pathlib import Path
import shutil
import subprocess
import tempfile
from time import monotonic, sleep
import unittest


SCRIPTS = Path(__file__).resolve().parent


@unittest.skipUnless(shutil.which("bash"), "load wrapper argument checks require Bash")
class LoadWrapperArgumentTests(unittest.TestCase):
    def test_help_and_argument_errors_never_start_load(self):
        common = ((("--help",), 0), (("-h",), 0), (("",), 2),
                  (("--unknown",), 2), (("--help", "extra"), 2))
        for wrapper, extra in (
            ("run_relay_soak.sh", (("unexpected",),)),
            ("run_unique_capacity.sh", (("--short", "--help"),
                                        ("--default-ttl", "extra"),
                                        ("--failure-probe", "--short"))),
        ):
            for args, code in (*common, *((invalid, 2) for invalid in extra)):
                with self.subTest(wrapper=wrapper, args=args), tempfile.TemporaryDirectory() as directory:
                    root = Path(directory)
                    stubs = root / "bin"
                    stubs.mkdir()
                    for name in ("flock", "mktemp", "go"):
                        stub = stubs / name
                        stub.write_text("#!/bin/bash\nprintf '%s\\n' \"$0\" >> \"$TEST_TOUCHED\"\nexit 99\n",
                                        encoding="utf-8")
                        stub.chmod(0o700)
                    env = dict(os.environ, PATH=str(stubs) + os.pathsep + os.environ["PATH"],
                               TMPDIR=directory, TEST_TOUCHED=str(root / "touched"))
                    result = subprocess.run(["bash", str(SCRIPTS / wrapper), *args], env=env,
                                            capture_output=True, text=True, timeout=5, check=False)
                    self.assertCountEqual(root.iterdir(), [stubs],
                                          "help/error created a lock/output or invoked a workload tool")
                    self.assertEqual(result.returncode, code, (result.stdout, result.stderr))
                    output, empty = (result.stderr, result.stdout) if code else (result.stdout, result.stderr)
                    self.assertEqual(empty, "")
                    self.assertIn(f"Usage: {wrapper}", output)


@unittest.skipUnless(all(shutil.which(tool) for tool in ("bash", "flock", "sha256sum", "tee")),
                     "load wrappers require Linux shell utilities")
class LoadWrapperLogTests(unittest.TestCase):
    def test_soak_and_unique_share_lock_across_artifact_directories(self):
        with tempfile.TemporaryDirectory() as directory:
            root = Path(directory)
            home, soak_tmp, unique_tmp, stubs = [root / p for p in ("home", "soak", "unique", "bin")]
            for folder in (home, soak_tmp, unique_tmp, stubs):
                folder.mkdir()
            release = root / "release"
            log = root / "workload"
            go = stubs / "go"
            go.write_text("""#!/bin/bash
case "$1" in
    version) echo 'fixture go version';;
    test)
        printf '%s\n' "$TMPDIR" >> "$TEST_LOG"
        if [[ -n "${RELAY_SOAK_REPORT:-}" ]]; then
            while [[ ! -e "$TEST_RELEASE" ]]; do sleep 0.01; done
        fi
        exit 37;;
    *) exit 99;;
esac
""", encoding="utf-8")
            go.chmod(0o700)
            env = dict(os.environ, HOME=str(home), PATH=str(stubs) + os.pathsep + os.environ["PATH"],
                       TEST_LOG=str(log), TEST_RELEASE=str(release))
            env.pop("RELAY_SOAK_REPORT", None)
            env.pop("RELAY_UNIQUE_REPORT", None)
            with subprocess.Popen(["bash", str(SCRIPTS / "run_relay_soak.sh")],
                                  env=dict(env, TMPDIR=str(soak_tmp)),
                                  stdout=subprocess.PIPE, stderr=subprocess.PIPE, text=True) as first:
                try:
                    deadline = monotonic() + 5
                    while (not log.exists() or not log.stat().st_size) and first.poll() is None and monotonic() < deadline:
                        sleep(0.01)
                    self.assertTrue(log.exists() and log.stat().st_size, "first workload did not start")
                    second = subprocess.run(["bash", str(SCRIPTS / "run_unique_capacity.sh"), "--short"],
                                            env=dict(env, TMPDIR=str(unique_tmp)), capture_output=True,
                                            text=True, timeout=5, check=False)
                    self.assertEqual(second.returncode, 2, (second.stdout, second.stderr))
                    self.assertIn("not starting competing load", second.stderr)
                    self.assertEqual(list(unique_tmp.iterdir()), [])
                    self.assertEqual(log.read_text().splitlines(), [str(soak_tmp)])
                finally:
                    release.touch()
                    out, err = first.communicate(timeout=5)
                self.assertEqual(first.returncode, 37, (out, err))
            after_release = subprocess.run(["bash", str(SCRIPTS / "run_unique_capacity.sh"), "--short"],
                                           env=dict(env, TMPDIR=str(unique_tmp)), capture_output=True,
                                           text=True, timeout=5, check=False)
            self.assertEqual(after_release.returncode, 37, (after_release.stdout, after_release.stderr))
            self.assertEqual(log.read_text().splitlines(), [str(soak_tmp), str(unique_tmp)])

    def test_failed_log_capture_cannot_report_success(self):
        for wrapper in ("run_relay_soak.sh", "run_unique_capacity.sh"):
            for test_status, tee_status in ((0, 0), (17, 0), (0, 23), (17, 23)):
                with self.subTest(wrapper=wrapper, test=test_status, tee=tee_status):
                    self.check_result(wrapper, test_status, tee_status)

    def test_successful_pipeline_still_needs_a_generated_report(self):
        for wrapper in ("run_relay_soak.sh", "run_unique_capacity.sh"):
            for report_kind in ("missing", "empty", "directory", "symlink"):
                with self.subTest(wrapper=wrapper, report_kind=report_kind):
                    self.check_result(wrapper, 0, 0, report_kind=report_kind)

    def test_nonempty_evidence_must_decode_and_match_the_harness(self):
        invalid = {
            "truncated": "invalid load report",
            "wrong_revision": "expected synthetic harness",
            "duplicate": "duplicate JSON field",
            "invalid_utf8": "invalid load report",
            "oversize": "exceeds the 4 MiB limit",
            "partial": None,
        }
        for wrapper in ("run_relay_soak.sh", "run_unique_capacity.sh"):
            for kind, diagnostic in invalid.items():
                with self.subTest(wrapper=wrapper, kind=kind):
                    expected = diagnostic or ("lacks a soak occupancy result"
                                              if wrapper == "run_relay_soak.sh"
                                              else "does not record a successful unique-capacity result")
                    self.check_result(wrapper, 0, 0, report_kind=kind, diagnostic=expected)

    def test_soak_requires_successful_nonpartial_occupancy_results(self):
        for kind in ("failed_occupancy", "partial_occupancy", "numeric_occupancy_pass"):
            with self.subTest(kind=kind):
                self.check_result("run_relay_soak.sh", 0, 0, report_kind=kind,
                                  diagnostic="does not record a successful soak occupancy result")

    def test_soak_requires_top_level_success_and_expiry_coverage(self):
        for kind, diagnostic in (
            ("missing_soak_success", "does not record a successful soak result"),
            ("failed_soak", "does not record a successful soak result"),
            ("numeric_soak_success", "does not record a successful soak result"),
            ("missing_expiry", "lacks a soak expiry and queue-full result"),
            ("failed_expiry", "does not record a successful soak result: expiry_and_queue_full"),
            ("partial_expiry", "does not record a successful soak result: expiry_and_queue_full"),
        ):
            with self.subTest(kind=kind):
                self.check_result("run_relay_soak.sh", 0, 0, report_kind=kind, diagnostic=diagnostic)

    def test_soak_accepts_explicit_full_cache_probe_skip(self):
        self.check_result("run_relay_soak.sh", 0, 0, report_kind="valid_probe_skip", should_pass=True)

    def test_soak_rejects_incomplete_or_miscounted_success_evidence(self):
        for kind, scenario in (
            ("placeholder_soak", "occupancy_900"),
            ("missing_active", "occupancy_900"),
            ("boolean_count", "occupancy_900"),
            ("miscounted_status", "occupancy_1024"),
            ("missed_disconnect", "occupancy_1024"),
            ("missing_queue_probe", "expiry_and_queue_full"),
            ("missing_expired_writes", "expiry_and_queue_full"),
        ):
            with self.subTest(kind=kind):
                self.check_result("run_relay_soak.sh", 0, 0, report_kind=kind,
                                  diagnostic=f"HTTP/expiry evidence is incomplete or inconsistent: {scenario}")

    def test_unique_wrappers_require_evidence_for_the_selected_workload(self):
        for mode, kind, diagnostic in (
            ("--short", "missing_scenario", "lacks a unique-capacity scenario"),
            ("--short", "failed_scenario", "does not record a successful unique-capacity scenario"),
            ("--short", "missing_ledger", "lacks a complete HTTP attempt ledger"),
            ("--short", "mismatched_ledger", "HTTP totals do not match the attempt ledger"),
            ("--short", "invalid_ledger_entry", "lacks a complete HTTP attempt ledger"),
            ("--short", "valid_default", "lacks a unique-capacity scenario"),
            ("--default-ttl", "wrong_mode", "lacks a unique-capacity scenario"),
            ("--default-ttl", "valid_default", None),
            ("--failure-probe", "failure_passed", "intentional failure probe unexpectedly exited zero"),
        ):
            with self.subTest(mode=mode, kind=kind):
                self.check_result("run_unique_capacity.sh", 0, 0, report_kind=kind,
                                  diagnostic=diagnostic, options=(mode,), should_pass=diagnostic is None,
                                  report_error_status=2 if mode == "--failure-probe" else 1)

    def test_probe_setup_failure_is_not_the_deliberate_exit_code(self):
        with tempfile.TemporaryDirectory() as directory:
            fake_go = Path(directory) / "go"
            fake_go.write_text("#!/bin/sh\nexit 1\n", encoding="utf-8")
            fake_go.chmod(0o700)
            env = dict(os.environ, PATH=directory + os.pathsep + os.environ["PATH"],
                       HOME=directory, TMPDIR=directory)
            result = subprocess.run(["bash", str(SCRIPTS / "run_unique_capacity.sh"), "--failure-probe"],
                                    env=env, capture_output=True, text=True, timeout=10, check=False)
            self.assertEqual(result.returncode, 2, (result.stdout, result.stderr))
            self.assertIn("intentional failure probe setup or artifact write failed", result.stderr)

    def test_probe_exit_one_requires_the_injected_failure_evidence(self):
        for kind, diagnostic in (
            ("failure_verified", "Verified intentional HTTP-500 failure evidence"),
            ("missing", "required report.json is missing"),
            ("failure_passed", "does not record a failed injected HTTP-500"),
            ("failure_wrong_status", "does not record exactly one invalid HTTP 500"),
            ("failure_wrong_ledger", "does not retain the failed per-hash ledger"),
        ):
            with self.subTest(kind=kind):
                self.check_result("run_unique_capacity.sh", 1, 0, report_kind=kind,
                                  options=("--failure-probe",), diagnostic=diagnostic,
                                  expected_probe_status=1 if kind == "failure_verified" else 2)
        self.check_result("run_unique_capacity.sh", 17, 0, report_kind="failure_verified",
                          options=("--failure-probe",), diagnostic="exited 17, expected 1",
                          expected_probe_status=2)
        self.check_result("run_unique_capacity.sh", 1, 23, report_kind="failure_verified",
                          options=("--failure-probe",), diagnostic="log capture failed",
                          expected_probe_status=2)

    def test_original_failure_takes_precedence_when_report_missing(self):
        for wrapper in ("run_relay_soak.sh", "run_unique_capacity.sh"):
            for test_status, tee_status in ((17, 0), (0, 23), (17, 23)):
                with self.subTest(wrapper=wrapper, test=test_status, tee=tee_status):
                    self.check_result(wrapper, test_status, tee_status, report_kind="missing")

    def check_result(self, wrapper, test_status, tee_status, *, report_kind="valid", diagnostic=None,
                     options=(), should_pass=None, report_error_status=1, expected_probe_status=None):
        with tempfile.TemporaryDirectory() as directory:
            root = Path(directory)
            stubs = root / "bin"
            stubs.mkdir()
            files = {
                "go": """#!/bin/bash
case "$1" in
    version) echo 'fixture go version';;
    test)
        report=${RELAY_UNIQUE_REPORT:-${RELAY_SOAK_REPORT:-}}
        test -n "$report" || exit 98
        if [[ -n "${RELAY_UNIQUE_REPORT:-}" ]]; then
            revision=unique-capacity-v1
            metrics='"passed":true'
            partial='"passed":false'
        else
            revision=http-fail-closed-v2
            metrics='"passed":true,"occupancy_900":{"requests":1,"passed":true},"occupancy_1024":{"requests":2,"passed":true},"expiry_and_queue_full":{"ttl_ms":250,"passed":true}'
            partial='"occupancy_900":{"requests":1,"passed":true}'
        fi
        if [[ -n "${RELAY_UNIQUE_REPORT:-}" && "$TEST_REPORT_KIND" == valid ]]; then
            TEST_REPORT_KIND=valid_unique
        fi
        case "$TEST_REPORT_KIND" in
            valid_unique|missing_scenario|failed_scenario|missing_ledger|mismatched_ledger|invalid_ledger_entry|valid_default|wrong_mode|failure_passed|failure_verified|failure_wrong_status|failure_wrong_ledger)
                python3 - "$report" "$TEST_REPORT_KIND" <<'FIXTURE'
import json
import sys
path, kind = sys.argv[1:]
names = ["no_peers", "count_limit", "bytes_before_count", "queue_rollback_partial_coverage_retry",
         "short_ttl_expiry_and_retry", "concurrent_unique", "writer_failure_then_retry", "continuous_unique_short_ttl"]
def successful():
    return {"passed": True, "http": {"attempts": 2, "responses": 2, "offered_unique_hashes": 1,
                                     "old_hash_retry_requests": 1, "queue_admissions": 1,
                                     "client_errors": 0, "invalid_responses": 0},
            "per_hash_ledger": {"0x" + "ab"*32: {"attempts": 2, "retry_attempts": 1, "queue_admissions": 1,
                                               "first_offer_valid_response": True, "last_attempt_valid_response": True}}}

scenarios = {"TestUniqueCapacity/" + name: successful() for name in names}
if kind == "missing_scenario":
    del scenarios["TestUniqueCapacity/continuous_unique_short_ttl"]
elif kind == "failed_scenario":
    scenarios["TestUniqueCapacity/no_peers"]["passed"] = 1
elif kind == "missing_ledger":
    del scenarios["TestUniqueCapacity/no_peers"]["per_hash_ledger"]
elif kind == "mismatched_ledger":
    scenarios["TestUniqueCapacity/no_peers"]["http"]["queue_admissions"] = 0
elif kind == "invalid_ledger_entry":
    scenarios["TestUniqueCapacity/no_peers"]["per_hash_ledger"]["0x" + "ab"*32]["retry_attempts"] = True
elif kind == "valid_default":
    scenarios = {"TestUniqueCapacityDefaultTTL/default_120s_ttl": successful()}
elif kind == "failure_passed":
    scenarios = {"TestUniqueCapacityFailureReport/injected_500": {"passed": True}}
passed = True
if kind in ("failure_verified", "failure_wrong_status", "failure_wrong_ledger"):
    passed = False
    status = "503" if kind == "failure_wrong_status" else "500"
    ledger = {} if kind == "failure_wrong_ledger" else {
        "0x" + "ab"*32: {"attempts": 1, "retry_attempts": 0, "first_offer_phase": "new_injected_500",
                        "first_offer_status": 500, "last_attempt_status": 500, "first_offer_valid_response": False,
                        "last_attempt_valid_response": False, "queue_admissions": 0}}
    scenarios = {"TestUniqueCapacityFailureReport/injected_500": {
        "passed": False, "http": {"attempts": 1, "offered_unique_hashes": 1, "responses": 1,
                                  "invalid_responses": 1, "queue_admissions": 0, "accepted_202": 0,
                                  "response_statuses": {status: 1}}, "per_hash_ledger": ledger}}
with open(path, "w", encoding="utf-8") as out:
    json.dump(dict(synthetic_only=True, harness_revision="unique-capacity-v1", passed=passed, **scenarios), out)
FIXTURE
                ;;
            truncated) printf '{"harness_revision":' > "$report";;
            duplicate) printf '{"synthetic_only":true,"synthetic_only":false}\n' > "$report";;
            wrong_revision) printf '{"harness_revision":"wrong","synthetic_only":true,%s}\n' "$metrics" > "$report";;
            partial) printf '{"harness_revision":"%s","synthetic_only":true,%s}\n' "$revision" "$partial" > "$report";;
            failed_occupancy|partial_occupancy|numeric_occupancy_pass)
                case "$TEST_REPORT_KIND" in
                    failed_occupancy) result='"passed":false';;
                    partial_occupancy) result='"passed":true,"partial_due_to_early_failure":true';;
                    numeric_occupancy_pass) result='"passed":1';;
                esac
                printf '{"harness_revision":"%s","synthetic_only":true,"occupancy_900":{"passed":true},"occupancy_1024":{%s}}\\n' "$revision" "$result" > "$report";;
            valid|valid_probe_skip|missing_soak_success|failed_soak|numeric_soak_success|missing_expiry|failed_expiry|partial_expiry|placeholder_soak|missing_active|boolean_count|miscounted_status|missed_disconnect|missing_queue_probe|missing_expired_writes)
                python3 - "$report" "$TEST_REPORT_KIND" <<'SOAK_FIXTURE'
import json
import sys
path, kind = sys.argv[1:]
def http_counts(prefix, status_counts):
    counts = sum(status_counts.values())
    result = {prefix + field: counts for field in ("attempts", "requests", "valid_responses")}
    for status, count in status_counts.items():
        result[prefix + status] = count
        result[prefix + "valid_" + status] = count
    return result

def occupancy(size, skip=False):
    cache_probe = 16 if size == 1024 and not skip else 0
    before = {"202": 10, "429": cache_probe, "503": 1}
    counts = http_counts("http_", before)
    counts.update(http_counts("all_http_", dict(before, **{"202": size + 10})))
    counts.update(phase_prefill_attempts=size, phase_active_load_attempts=10,
                  phase_disconnected_probe_attempts=1, phase_cache_full_probe_attempts=cache_probe)
    if skip:
        counts["full_cache_probe_skipped_not_full"] = 1
    return {"passed": True, "actual_prefill": size, "warmup_queue_admissions": size,
            "active_http_requests": 10, "counts": counts}

expiry = http_counts("http_", {"202": 65, "429": 1})
expiry.update(http_counts("all_http_", {"202": 65, "429": 1}))
expiry.update(phase_expiry_admission_attempts=65, phase_queue_full_probe_attempts=1,
              fixture_decoded=1, writer_skipped_expired_by_conservation=64,
              write_completed_after_cache_expiry=1)
value = dict(synthetic_only=True, harness_revision="http-fail-closed-v2", passed=True,
             occupancy_900=occupancy(900), occupancy_1024=occupancy(1024, skip=kind == "valid_probe_skip"),
             expiry_and_queue_full={"passed": True, "ttl_ms": 250, "counts": expiry})
if kind == "missing_soak_success":
    del value["passed"]
elif kind == "failed_soak":
    value["passed"] = False
elif kind == "numeric_soak_success":
    value["passed"] = 1
elif kind == "missing_expiry":
    del value["expiry_and_queue_full"]
elif kind == "failed_expiry":
    value["expiry_and_queue_full"]["passed"] = False
elif kind == "partial_expiry":
    value["expiry_and_queue_full"]["partial_due_to_early_failure"] = True
elif kind == "placeholder_soak":
    value["occupancy_900"] = {"passed": True}
elif kind == "missing_active":
    del value["occupancy_900"]["active_http_requests"]
elif kind == "boolean_count":
    value["occupancy_900"]["counts"]["http_503"] = True
elif kind == "miscounted_status":
    value["occupancy_1024"]["counts"]["http_429"] += 1
elif kind == "missed_disconnect":
    del value["occupancy_1024"]["counts"]["phase_disconnected_probe_attempts"]
elif kind == "missing_queue_probe":
    del expiry["phase_queue_full_probe_attempts"]
elif kind == "missing_expired_writes":
    del expiry["writer_skipped_expired_by_conservation"]
with open(path, "w", encoding="utf-8") as out:
    json.dump(value, out)
SOAK_FIXTURE
                ;;
            invalid_utf8) printf '{"foo":"\\377"}\n' > "$report";;
            oversize) python3 -c 'import sys; open(sys.argv[1], "wb").truncate(4194305)' "$report";;
            missing) :;;
            empty) touch "$report";;
            directory) mkdir "$report";;
            symlink)
                printf '{"passed":true}\n' > "$report.other"
                ln -s "$report.other" "$report";;
            *) exit 97;;
        esac
        echo 'fixture test result'
        exit "$TEST_GO_STATUS";;
    *) exit 99;;
esac
""",
                "tee": """#!/bin/bash
if [[ "$TEST_TEE_STATUS" != 0 ]]; then
    cat >/dev/null
    echo 'fixture log write failed' >&2
    exit "$TEST_TEE_STATUS"
fi
exec "$TEST_REAL_TEE" "$@"
""",
            }
            for name, body in files.items():
                path = stubs / name
                path.write_text(body, encoding="utf-8")
                path.chmod(0o700)
            env = dict(os.environ, PATH=str(stubs) + os.pathsep + os.environ["PATH"],
                       HOME=directory, TMPDIR=directory, TEST_GO_STATUS=str(test_status),
                       TEST_TEE_STATUS=str(tee_status), TEST_REAL_TEE=shutil.which("tee"),
                       TEST_REPORT_KIND=report_kind)
            result = subprocess.run(["bash", str(SCRIPTS / wrapper), *options], env=env, capture_output=True,
                                    text=True, timeout=10, check=False)
            reports = [path for path in root.glob("bsc-relay-*") if path.is_dir()]
            self.assertEqual(len(reports), 1, (result.stdout, result.stderr))
            report = reports[0]
            valid = report_kind == "valid" if should_pass is None else should_pass
            invalid_report = not test_status and not tee_status and not valid
            expected = test_status or tee_status or (report_error_status if invalid_report else 0)
            if expected_probe_status is not None:
                expected = expected_probe_status
                self.assertEqual(result.returncode, expected, (result.stdout, result.stderr))
                self.assertEqual((report / "exit-code.txt").read_text(), f"{expected}\n")
                output = result.stdout if expected == 1 else result.stderr
                self.assertIn(diagnostic, output)
                self.assertIn(f"Exit={expected};", output)
                return
            self.assertEqual(result.returncode, expected, (result.stdout, result.stderr))
            self.assertEqual((report / "exit-code.txt").read_text(), f"{expected}\n")
            if invalid_report:
                self.assertIn(diagnostic or "required report.json is missing, empty, or not a regular non-symlink file",
                              result.stderr)
                self.assertIn(f"Exit={expected};", result.stderr)
                self.assertNotIn("Exit=0;", result.stdout)
            else:
                self.assertNotIn("required report.json", result.stderr)
            if tee_status:
                self.assertIn(f"log capture failed (tee exit 23); test exit={test_status}", result.stderr)
                self.assertIn(f"Exit={expected};", result.stderr)
                self.assertNotIn("Exit=0;", result.stdout)
            else:
                self.assertIn("fixture test result", (report / "test.log").read_text())


if __name__ == "__main__":
    unittest.main()
