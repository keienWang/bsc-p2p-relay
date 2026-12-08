#!/usr/bin/env python3
# SPDX-License-Identifier: GPL-3.0-or-later
"""Check one local Relay readiness response without submitting anything."""
import argparse
import errno
import http.client
import json
import pathlib
import sys
import time
import urllib.error
import urllib.request

from capture_stats import (NoRedirect, check_capture_destination, fetch_time_limit,
                           loopback_base, parse_deadline, parse_fetch_deadline, save_new_snapshot)
from smoke import read_observation_body, unique_object

CHAIN_IDS = {"mainnet": "56", "testnet": "97"}
MAX_PEERS = 200
MAX_ATTEMPTS = 20
DEFAULT_RETRY_INTERVAL_MS = 250
MAX_RETRY_INTERVAL_MS = 5000
OBSERVATION_ERRORS = (OSError, ValueError, AssertionError, RecursionError, http.client.HTTPException)
OCCUPANCY_FIELDS = {"cached_transactions", "cached_bytes"}
PEER_FIELDS = {"ready_peers", "connected_peers"}
WRITE_FIELDS = {"written_messages", "write_failures"}
HEALTH_FIELDS = {"network", "chain_id", "confirmation_tracking"} | OCCUPANCY_FIELDS | PEER_FIELDS | WRITE_FIELDS


def decode_readiness(payload, status):
    value = json.loads(payload, object_pairs_hook=unique_object)
    if type(value) is not dict or set(value) != HEALTH_FIELDS:
        raise ValueError("unexpected readiness object fields")
    network = value["network"]
    if type(network) is not str or network not in CHAIN_IDS or value["chain_id"] != CHAIN_IDS[network]:
        raise ValueError("invalid readiness network/chain identity")
    if value["confirmation_tracking"] is not False:
        raise ValueError("invalid readiness confirmation_tracking flag")
    for fields, maximum in ((PEER_FIELDS, MAX_PEERS), (OCCUPANCY_FIELDS, (1 << 63) - 1),
                            (WRITE_FIELDS, (1 << 64) - 1)):
        if any(type(value[key]) is not int or not 0 <= value[key] <= maximum for key in fields):
            raise ValueError("invalid readiness peer, occupancy, or write count")
    count, size = value["cached_transactions"], value["cached_bytes"]
    if size < count or (count == 0 and size != 0):
        raise ValueError("readiness cache count and bytes disagree")
    ready = value["ready_peers"]
    if ready > value["connected_peers"] or status != (200 if ready else 503):
        raise ValueError("readiness status and peer counts disagree")
    return value


def probe(address, fetch_deadline=None):
    base = loopback_base(address)
    opener = urllib.request.build_opener(urllib.request.ProxyHandler({}), NoRedirect())
    with fetch_time_limit(fetch_deadline):
        try:
            response = opener.open(base + "/readyz", timeout=2)
        except urllib.error.HTTPError as error:
            if error.code != 503:
                error.close()
                raise
            response = error  # 503 can be a valid readiness observation.
        with response:
            if response.status not in (200, 503):
                raise ValueError(f"unexpected readiness HTTP status {response.status}")
            return decode_readiness(read_observation_body(response, "readiness"), response.status)


def parse_min_ready_peers(value):
    try:
        count = int(value)
    except ValueError:
        count = 0
    if not 1 <= count <= MAX_PEERS:
        raise argparse.ArgumentTypeError(f"minimum ready peers must be an integer from 1 to {MAX_PEERS}")
    return count


def parse_attempts(value):
    try:
        count = int(value)
    except ValueError:
        count = 0
    if not 1 <= count <= MAX_ATTEMPTS:
        raise argparse.ArgumentTypeError(f"attempts must be an integer from 1 to {MAX_ATTEMPTS}")
    return count


def parse_consecutive_ready(value):
    try:
        return parse_attempts(value)
    except argparse.ArgumentTypeError as error:
        raise argparse.ArgumentTypeError(f"consecutive ready samples must be an integer from 1 to {MAX_ATTEMPTS}") from error


def parse_retry_interval_ms(value):
    if value.isascii() and value.isdecimal():
        digits = value.lstrip("0")
        if 1 <= len(digits) <= 4 and DEFAULT_RETRY_INTERVAL_MS <= int(digits) <= MAX_RETRY_INTERVAL_MS:
            return int(digits)
    raise argparse.ArgumentTypeError(
        f"retry interval must be an ASCII integer from {DEFAULT_RETRY_INTERVAL_MS} to {MAX_RETRY_INTERVAL_MS} ms")


def remaining_seconds(deadline):
    if deadline is None:
        return None
    remaining = deadline - time.monotonic()
    if remaining <= 0:
        raise TimeoutError("readiness total deadline exceeded")
    return remaining


def transport_failure(error):
    if isinstance(error, http.client.RemoteDisconnected):
        return "early_disconnect"  # EOF before any HTTP status, not an incomplete body.
    if (type(error) is urllib.error.URLError
            and isinstance(error.reason, ConnectionRefusedError)
            and error.reason.errno == errno.ECONNREFUSED):
        return "connection_refused"
    if (isinstance(error, TimeoutError)
            or (type(error) is urllib.error.URLError and isinstance(error.reason, TimeoutError))):
        return "fetch_timeout"
    return None


def trace_attempt(args, attempt, started_ns, outcome, detail=""):
    if started_ns is not None:
        microseconds = (time.monotonic_ns() - started_ns) // 1000
        millis, fraction = divmod(microseconds, 1000)
        print(f"readiness attempt {attempt}/{args.attempts}: {outcome}{detail} "
              f"elapsed_ms={millis}.{fraction:03d}", file=sys.stderr)


def check_attempt_deadline(deadline, args, attempt, started_ns):
    try:
        remaining_seconds(deadline)
    except TimeoutError:
        trace_attempt(args, attempt, started_ns, "total_deadline")
        raise


def observe_readiness(args):
    deadline = None if args.total_deadline is None else time.monotonic() + args.total_deadline
    delay = (args.retry_interval_ms or DEFAULT_RETRY_INTERVAL_MS) / 1000
    expected_network = args.expect_network
    consecutive = 0
    for attempt in range(1, args.attempts + 1):
        remaining = remaining_seconds(deadline)
        fetch_deadline = args.fetch_deadline
        if remaining is not None:
            fetch_deadline = remaining if fetch_deadline is None else min(fetch_deadline, remaining)
        started_ns = time.monotonic_ns() if args.trace_attempts else None
        try:
            result = probe(args.api, fetch_deadline)
        except OBSERVATION_ERRORS as error:
            check_attempt_deadline(deadline, args, attempt, started_ns)
            failure = transport_failure(error)
            retry = attempt < args.attempts and (
                (failure == "early_disconnect" and args.retry_early_disconnect)
                or (failure == "connection_refused" and args.retry_connection_refused))
            trace_attempt(args, attempt, started_ns, failure or "unavailable", " retrying" if retry else "")
            if not retry:
                raise
            consecutive = 0
        else:
            # Never publish a sample delivered after the deadline.
            check_attempt_deadline(deadline, args, attempt, started_ns)
            if expected_network is None:
                expected_network = result["network"]
            elif result["network"] != expected_network:
                trace_attempt(args, attempt, started_ns, "network_mismatch")
                raise ValueError(f"network mismatch: expected {expected_network}, reported {result['network']}")
            meets_threshold = result["ready_peers"] >= args.min_ready_peers
            consecutive = consecutive + 1 if meets_threshold else 0
            if args.trace_attempts:
                trace_attempt(args, attempt, started_ns, "at_threshold" if meets_threshold else "below_threshold",
                              f" ready={result['ready_peers']}/{args.min_ready_peers}"
                              f" streak={consecutive}/{args.consecutive_ready}")
            if consecutive >= args.consecutive_ready or attempt == args.attempts:
                return result, consecutive
        remaining = remaining_seconds(deadline)
        time.sleep(delay if remaining is None else min(delay, remaining))


def main(argv=None):
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("api", help="literal loopback IP:port, e.g. 127.0.0.1:8787 or [::1]:8787")
    parser.add_argument("--expect-network", choices=tuple(CHAIN_IDS),
                        help="reject observations from a different configured network")
    parser.add_argument("--min-ready-peers", type=parse_min_ready_peers, default=1, metavar="COUNT",
                        help=f"minimum ready peers for exit 0 (1 to {MAX_PEERS}, default 1)")
    parser.add_argument("--fetch-deadline", type=parse_fetch_deadline, metavar="SECONDS",
                        help="optional POSIX wall-clock limit for the fetch, 0.001 to 60 seconds")
    parser.add_argument("--total-deadline", type=lambda value: parse_deadline(value, "total deadline"), metavar="SECONDS",
                        help="optional POSIX elapsed limit for all waits and fetches, 0.001 to 60 seconds")
    parser.add_argument("--attempts", type=parse_attempts, default=1, metavar="COUNT",
                        help=f"at most {MAX_ATTEMPTS} GETs; more than one requires an explicit deadline")
    parser.add_argument("--consecutive-ready", type=parse_consecutive_ready, default=1, metavar="COUNT",
                        help="consecutive samples at the peer threshold for exit 0 (default 1, at most --attempts)")
    parser.add_argument("--retry-interval-ms", type=parse_retry_interval_ms, metavar="MILLISECONDS",
                        help=f"delay between attempts ({DEFAULT_RETRY_INTERVAL_MS} to "
                             f"{MAX_RETRY_INTERVAL_MS} ms, default {DEFAULT_RETRY_INTERVAL_MS})")
    parser.add_argument("--retry-connection-refused", action="store_true",
                        help="retry loopback connection refusal; requires multiple attempts and a total deadline")
    parser.add_argument("--retry-early-disconnect", action="store_true",
                        help="retry a connection closed before the HTTP status; requires multiple attempts and a total deadline")
    parser.add_argument("--trace-attempts", action="store_true",
                        help="write bounded per-attempt outcomes and fetch times to stderr")
    parser.add_argument("--output", type=pathlib.Path, metavar="FILE",
                        help="save the validated observation to a new file instead of stdout")
    parser.add_argument("--ready-only", action="store_true",
                        help="create the output file only when the readiness gate passes; requires --output")
    args = parser.parse_args(argv)
    if args.ready_only and args.output is None:
        parser.error("--ready-only requires --output")
    if args.retry_interval_ms is not None and args.attempts < 2:
        parser.error("an explicit retry interval requires --attempts above 1")
    if args.consecutive_ready > args.attempts:
        parser.error("--consecutive-ready cannot exceed --attempts")
    if args.retry_connection_refused and (args.attempts < 2 or args.total_deadline is None):
        parser.error("--retry-connection-refused requires --attempts above 1 and --total-deadline")
    if args.retry_early_disconnect and (args.attempts < 2 or args.total_deadline is None):
        parser.error("--retry-early-disconnect requires --attempts above 1 and --total-deadline")
    if args.attempts > 1 and args.fetch_deadline is None and args.total_deadline is None:
        parser.error("--attempts above 1 requires --fetch-deadline or --total-deadline")
    try:
        if args.output is not None:
            check_capture_destination(args.output)
        result, consecutive = observe_readiness(args)
        passed = consecutive >= args.consecutive_ready
        if args.output is not None and (passed or not args.ready_only):
            save_new_snapshot(args.output, result)
    except OBSERVATION_ERRORS as error:
        print(f"readiness unavailable: {error}", file=sys.stderr)
        return 1
    if args.output is None:
        print(json.dumps(result, sort_keys=True))
    if passed:
        return 0
    if args.consecutive_ready > 1:
        print(f"readiness threshold not sustained: {consecutive}/{args.consecutive_ready} consecutive ready samples",
              file=sys.stderr)
    elif args.ready_only:
        print(f"readiness peer threshold not met: {result['ready_peers']}/{args.min_ready_peers} ready peers",
              file=sys.stderr)
    return 3


if __name__ == "__main__":
    sys.exit(main())
