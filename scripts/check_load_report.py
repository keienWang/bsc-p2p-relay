#!/usr/bin/env python3
# SPDX-License-Identifier: GPL-3.0-or-later
"""Check that an isolated load run produced the expected local evidence."""
import argparse
import json
import os
import pathlib
import re
import stat
import sys

MAX_REPORT_BYTES = 4 * 1024 * 1024
FAILURE_SCENARIO = "TestUniqueCapacityFailureReport/injected_500"
REVISIONS = {"soak": "http-fail-closed-v2", "unique": "unique-capacity-v1"}

UNIQUE_SCENARIOS = {
    "short": tuple("TestUniqueCapacity/" + name for name in (
        "no_peers", "count_limit", "bytes_before_count", "queue_rollback_partial_coverage_retry",
        "short_ttl_expiry_and_retry", "concurrent_unique", "writer_failure_then_retry",
        "continuous_unique_short_ttl",
    )),
    "default-ttl": ("TestUniqueCapacityDefaultTTL/default_120s_ttl",),
    "failure-probe": (FAILURE_SCENARIO,),
}


def unique_object(pairs):
    result = {}
    for key, value in pairs:
        if key in result:
            raise ValueError("duplicate JSON field")
        result[key] = value
    return result


def reject_constant(_value):
    raise ValueError("non-JSON number")


def read_report(path):
    error = "required report.json is missing, empty, or not a regular non-symlink file"
    if not stat.S_ISREG(path.lstat().st_mode):
        raise ValueError(error)

    def open_report(filename, flags):
        return os.open(filename, flags | getattr(os, "O_NOFOLLOW", 0) | getattr(os, "O_NONBLOCK", 0))

    with open(path, "rb", opener=open_report) as source:
        if not stat.S_ISREG(os.fstat(source.fileno()).st_mode):
            raise ValueError(error)
        data = source.read(MAX_REPORT_BYTES + 1)
    if not data:
        raise ValueError(error)
    if len(data) > MAX_REPORT_BYTES:
        raise ValueError("required report.json exceeds the 4 MiB limit")
    return json.loads(data.decode("utf-8"), object_pairs_hook=unique_object, parse_constant=reject_constant)


def exact_counts(obj, expected):
    return type(obj) is dict and all(type(obj.get(key)) is int and obj[key] == value
                                     for key, value in expected.items())


def validate_failure_probe(report):
    result = report.get(FAILURE_SCENARIO)
    if report.get("passed") is not False or type(result) is not dict or result.get("passed") is not False:
        raise ValueError("required report.json does not record a failed injected HTTP-500 scenario")
    http = result.get("http")
    if (not exact_counts(http, {"attempts": 1, "offered_unique_hashes": 1, "responses": 1,
                                "invalid_responses": 1, "accepted_202": 0, "queue_admissions": 0})
            or not exact_counts(http.get("response_statuses"), {"500": 1})
            or len(http["response_statuses"]) != 1):
        raise ValueError("required report.json does not record exactly one invalid HTTP 500 without admission")
    ledger = result.get("per_hash_ledger")
    if type(ledger) is not dict or len(ledger) != 1:
        raise ValueError("required report.json does not retain the failed per-hash ledger")
    key, attempt = next(iter(ledger.items()))
    if (not re.fullmatch(r"0x[0-9a-f]{64}", key)
            or not exact_counts(attempt, {"attempts": 1, "retry_attempts": 0, "first_offer_status": 500,
                                          "last_attempt_status": 500, "queue_admissions": 0})
            or attempt.get("first_offer_phase") != "new_injected_500"
            or attempt.get("first_offer_valid_response") is not False
            or attempt.get("last_attempt_valid_response") is not False):
        raise ValueError("required report.json does not retain the failed per-hash ledger")



def count(value):
    return type(value) is int and value >= 0


def validate_successful_unique_scenario(scenario, key):
    """Corroborate a successful scenario with its saved attempt denominators."""
    http = scenario.get("http")
    ledger = scenario.get("per_hash_ledger")
    error = f"required report.json lacks a complete HTTP attempt ledger: {key}"
    if type(http) is not dict or type(ledger) is not dict or not ledger:
        raise ValueError(error)
    attempts = retries = admissions = 0
    for hash_value, entry in ledger.items():
        if not re.fullmatch(r"0x[0-9a-f]{64}", hash_value) or type(entry) is not dict:
            raise ValueError(error)
        row = tuple(entry.get(name) for name in ("attempts", "retry_attempts", "queue_admissions"))
        if (not all(count(value) for value in row) or row[0] != 1 + row[1]
                or entry.get("first_offer_valid_response") is not True
                or entry.get("last_attempt_valid_response") is not True):
            raise ValueError(error)
        attempts += row[0]
        retries += row[1]
        admissions += row[2]
    if not exact_counts(http, {"attempts": attempts, "responses": attempts,
                               "offered_unique_hashes": len(ledger), "old_hash_retry_requests": retries,
                               "queue_admissions": admissions, "client_errors": 0, "invalid_responses": 0}):
        raise ValueError(f"required report.json HTTP totals do not match the attempt ledger: {key}")


def validate_report(report, harness, unique_mode="short"):
    if (type(report) is not dict or report.get("harness_revision") != REVISIONS[harness]
            or report.get("synthetic_only") is not True):
        raise ValueError("required report.json does not identify the expected synthetic harness")
    if harness == "soak":
        for key in ("occupancy_900", "occupancy_1024"):
            result = report.get(key)
            if type(result) is not dict or not result:
                raise ValueError(f"required report.json lacks a soak occupancy result: {key}")
            if result.get("passed") is not True or result.get("partial_due_to_early_failure", False) is not False:
                raise ValueError(f"required report.json does not record a successful soak occupancy result: {key}")
        if report.get("passed") is not True:
            raise ValueError("required report.json does not record a successful soak result")
        expiry = report.get("expiry_and_queue_full")
        if type(expiry) is not dict or not expiry:
            raise ValueError("required report.json lacks a soak expiry and queue-full result")
        if expiry.get("passed") is not True or expiry.get("partial_due_to_early_failure", False) is not False:
            raise ValueError("required report.json does not record a successful soak result: expiry_and_queue_full")
    elif unique_mode == "failure-probe":
        validate_failure_probe(report)
    else:
        if report.get("passed") is not True:
            raise ValueError("required report.json does not record a successful unique-capacity result")
        for key in UNIQUE_SCENARIOS[unique_mode]:
            scenario = report.get(key)
            if type(scenario) is not dict:
                raise ValueError(f"required report.json lacks a unique-capacity scenario: {key}")
            if scenario.get("passed") is not True:
                raise ValueError(f"required report.json does not record a successful unique-capacity scenario: {key}")
            validate_successful_unique_scenario(scenario, key)


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("harness", choices=tuple(REVISIONS))
    parser.add_argument("report", type=pathlib.Path)
    parser.add_argument("--unique-mode", choices=tuple(UNIQUE_SCENARIOS),
                        help="scenario set to require for unique-capacity evidence (default: short)")
    args = parser.parse_args()
    if args.unique_mode is not None and args.harness != "unique":
        parser.error("--unique-mode requires the unique harness")
    try:
        validate_report(read_report(args.report), args.harness, args.unique_mode or "short")
    except FileNotFoundError:
        print("ERROR: required report.json is missing, empty, or not a regular non-symlink file", file=sys.stderr)
        return 1
    except (OSError, ValueError, RecursionError) as error:
        print(f"ERROR: invalid load report: {error}", file=sys.stderr)
        return 1
    return 0


if __name__ == "__main__":
    sys.exit(main())
