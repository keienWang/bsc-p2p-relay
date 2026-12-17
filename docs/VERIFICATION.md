# Local verification records

Results are specific to the source and scope stated in each record. Historical
failures or passes below are not claims about an untested later commit.

## Verify hosted CI for an exact candidate

A green badge for the default branch or a previous commit does not verify a
candidate. If a filtered run list is empty, check the repository's Actions
page for the push run and open its summary. Match the full source SHA, event,
and workflow. Treat a run you cannot find or match as unverified, not failed.

For example, run [49355841997](https://github.com/keienWang/bsc-p2p-relay/actions/runs/49355841997)
verified candidate `10ce55c6c2a3d61b97328cbcabc229299de8f611`. With
`curl` and `jq`, the following checks the run record directly. Replace both
values for a different candidate.

```sh
sha=10ce55c6c2a3d61b97328cbcabc229299de8f611
run_id=49355841997
run_json=$(curl -fsS --max-time 20 \
  "https://api.github.com/repos/keienWang/bsc-p2p-relay/actions/runs/$run_id") &&
printf '%s\n' "$run_json" | jq -e --arg sha "$sha" '
  .head_sha == $sha and .event == "push" and
  .path == ".github/workflows/ci.yml" and
  .status == "completed" and .conclusion == "success"
'
```

Then open the same run's jobs list and check that each job required for the
intended scope ran and passed. A successful run record by itself does not
verify a skipped job, a release artifact, or that the candidate is on main.


### Record the attempt if a workflow is rerun

GitHub keeps the same run ID when jobs are rerun. Record the `run_attempt`
from the run record, and use the
[attempt-specific jobs endpoint](https://docs.github.com/en/rest/actions/workflow-jobs#list-jobs-for-a-workflow-run-attempt)
rather than a list combining attempts. For the same `run_id` and `run_json`
from above:

```sh
attempt=$(printf '%s\n' "$run_json" | jq -er '.run_attempt | select(type == "number" and . >= 1 and . == floor)') &&
curl -fsS --max-time 20 \
  "https://api.github.com/repos/keienWang/bsc-p2p-relay/actions/runs/$run_id/attempts/$attempt/jobs?per_page=100"
```

In the returned list, check the required names and their conclusions. A
partial rerun may not execute all required jobs. If a job is missing from
this attempt, don't report it as having run or passed in this attempt:
record any earlier pass with its own attempt number, separately. If the
attempt-specific list cannot be verified, leave attempt-level coverage
unverified rather than marking it failed.

## Repeated static-peer redial over loopback

The hosted default job runs this tagged race test as a separate step. To
exercise the same gate with a qualified local Linux/amd64 toolchain and cached
dependencies, run it separately from the default suite:

```sh
python3 scripts/linux_build.py loopback-test
```

It verifies two transient disconnects and fresh sessions for the same static
peer over actual TCP/RLPx, with a synthetic genesis and IPv4 loopback-only
network restrictions. A real loopback HTTP listener verifies `/readyz` switches
from 200 to 503 and back during each cycle, while `/v1/stats` keeps the same
instance and creation time with no submissions. Allow about 70 seconds for the
pinned BSC dial-history cooldown (35 seconds per cycle); the test does not
override it. This exercises
connection recovery without sending transactions and does not establish
public-peer stability, official-pool acceptance, or WAN reconnection latency.

The same tagged gate also verifies mixed receive capability: one opted-out
loopback peer stays connected while the only receive-capable peer leaves and a
fresh receiver joins. The actual HTTP endpoints report connected/ready counts
of 2/1, 1/0 and 2/1, with readiness statuses 200, 503 and 200 respectively.
The statistics instance stays stable with no application traffic or submissions.

The gate requires named passes for repeated redial, mixed receive capability,
and closing an active local transport. Go's overall PASS alone is insufficient:
the gate fails if any of these cases is absent or skipped.

## Node lifecycle hardening, 2026-11-11

The [lifecycle verification record](NODE_LIFECYCLE.md#independent-review-and-aggregate-local-verification)
binds the retained old-code failure, author and independent focused race passes,
initial documentation/Python failures and their correction, and aggregate checks
on `a7c2d0d0b07eb42d15f0faabd16ab62b8f8b8354`. Default vet/race/build, 43 Python
tests, format/module/dependency checks and process smoke passed, as did the exact
official-txpool tagged guard/vet/race scope. This is local API lifecycle hardening,
not a demonstrated remote exploit or a full startup/network-safety guarantee.
Fresh vulnerability scanning, the separate tagged canonical suite, hosted CI and
production acceptance were not rerun or completed by this work. The final
verification-document changes do not alter the tested Go sources.

## Latest cache integration record

The indexed-cache and conservative bulk-expiry implementation was locally
integrated at `2dd88ac3cbbf09ed3234173139ff667c9bb63c17` on 2026-11-10. The
[complete integration record](CACHE_BULK_EXPIRY.md#independent-review-and-integrated-local-validation)
binds the independent review, six serial local verification phases, exact command
scopes, durations and log hashes. Default race/vet/build/smoke, module/guard checks,
10 Python tests, actual official-txpool tagged race/vet/guard, and the default plus
tagged test-graph vulnerability scans passed. All scanners reported no findings.
This is not hosted-CI confirmation, public-network delivery, modern BLS safety or
production certification. The unchanged third research job still needs to pass
on the exact eventual public commit with the two other jobs.

## Historical initial implementation

This section records the initial implementation. For the subsequent dependency remediation and currently passing local security gate, see [CI_SECURITY_FIX.md](CI_SECURITY_FIX.md).

Date: 2026-11-10. Source implementation: `82db9454e094a8eb0f9c0e993335ab11c2e2f57d`; subsequent verification-document commits do not change that implementation. Environment: Linux amd64, Go 1.26.10. This is not a production certification.

## Passed

- `go vet ./...`
- `go test -race -count=1 -timeout=120s ./...`
- `go build -trimpath -buildvcs=false -o bin/bsc-relay ./cmd/bsc-relay`
- `go mod verify` (all resolved modules verified)
- `python3 scripts/smoke.py bin/bsc-relay`: process start, health, no-peer readiness 503, malformed submission 400, graceful SIGTERM, no persistent files in the process working directory. Both clean shutdown and forced HTTP drain checks require the owned relay to be running immediately before SIGTERM. An already exited child cannot pass by leaving the expected status or log behind.
- Core Go statement coverage: **80.5%**. CLI Go coverage is 0%; process smoke is separate and is not counted by Go coverage instrumentation.
- Ten-second bounded fuzz run: 497 executions, no failure. This short run is a smoke test of the fuzz harness, not exhaustive fuzzing.
- Official library compatibility: BSC eth/68 status/upgrade handshake, transaction encodings, opt-out, malformed handshakes, matching request IDs, synthetic fork IDs at Jenner activation and one second on either side, loopback RLPx, and large-block connection survival.
- Reconnection retry, full queue/cache handling, concurrent duplicates, TTL deadlines, late pooled-response resolution, and Host/Origin guards.

Validation-only microbenchmarks on an Intel Xeon Platinum 8573C instance were approximately 53–55 microseconds per transaction for types 0/1/2 (1.5–1.7 KiB allocations). These measure decoding/signature checks, **not end-to-end broadcast throughput, latency, or production capacity**.

## Remaining failed or blocked gates

- `govulncheck` is **nonzero** with remaining GO-2026-4479 in pion/dtls/v2. See SECURITY_REVIEW.md. CI intentionally preserves this failure rather than suppressing it.
- Public BSC bootnode TCP probe returned `Network is unreachable` in this environment. No public-peer retention, full official-node txpool acceptance, mainnet transaction, or testnet transaction success is claimed.
- Hosted CI has not been verified on GitHub.
- Stage 2 consensus/head/receipt/finality verification is not implemented.
- Extended load, soak, formal dependency-license review, and release signing/distribution are pending.

## Binary reachability evidence

The local validation binary, built with `-trimpath -buildvcs=false`, has SHA-256:

`b74d6c32d469a209d97e362ea4b414ea8ded29f74357fc6761a7ad72c62d4981`

`go tool nm` was searched for `github.com/pion/dtls/v2.Client`, `.Dial`, `(*Conn).handshake`, `(*Conn).Read`, `(*Conn).Write`, and `github.com/pion/stun/v2.DialURI`; no matching symbols appeared. This supports the source-level observation that the examined binary does not contain those DTLS session entry points. It is not proof of absence of every exploitable path, does not make the dependency scan pass, and is not a substitute for review of a final distributed binary.

The binary is a local QA artifact, not a published release. Rebuild and revalidate the exact release commit before distributing it.


## Submission statistics verification, 2026-11-10

The [full submission-statistics verification record](OBSERVABILITY_VERIFICATION_2026-11-10.md)
binds frozen implementation/regression source `0c8bdd864adcdd65fa74cdfd28922878eec3177c`
and the later process-smoke-only source `7b56311f6ae4b29e1915afe5399aab1d552cda3e`
to default, actual officialpool and canonical-isolation checks, four successful
scanner scopes, a new ten-second fuzz run, and the real binary stats smoke.
The record preserves the original fuzz outer-timeout, offline scanner-launch
failure and fixture-output preparation failure alongside explicitly authorized
corrections. It does not call those initial attempts successful, overwrite earlier
measurements, claim hosted CI, or close production/BLS/verified-head gates.


### Stats smoke framing follow-up

The [framing-fault follow-up](OBSERVABILITY_VERIFICATION_2026-11-10.md#smoke-framing-fault-follow-up)
records the test-only correction at `d22aacc03f2e07bf74c9b6fe6fd92d4d2ee803c6`:
explicit bounded Content-Length agreement and conservative transfer-coding
rejection, real in-memory HTTPResponse negative fixtures, 43 passing Python tests
and one passing actual-binary smoke. The earlier binary observations remain
valid, but did not exercise this false-green framing fault. Runtime sources and
prior full-suite/failed-attempt evidence are unchanged.
