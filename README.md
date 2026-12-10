# BSC P2P Relay

A Stage 1, memory-only relay for **already signed BNB Smart Chain transactions**, using devp2p directly. No external RPC service and no chain database are required. This is an experimental transport component, not a full node, wallet, validator, or production transaction-delivery service.

**HTTP acceptance means local queue admission only. It does not mean a peer accepted the transaction, that it propagated, or that it was included or finalized.**

Repository: https://github.com/keienWang/bsc-p2p-relay. Go module: `github.com/keienWang/bsc-p2p-relay`.

The BSC STUN compatibility adapter and its security rationale are documented in [compat/stunv2](compat/stunv2/README.md) and [the CI security fix](docs/CI_SECURITY_FIX.md).

## Scope

- Accept signed raw transactions over a loopback-only HTTP API.
- Validate canonical encoding, replay protection, chain ID, and recoverable signature locally.
- Support transaction types 0 (legacy), 1 (access list), and 2 (dynamic fee). Blob and set-code transactions are rejected.
- Connect to BSC peers using eth/68 and BSC's Status plus UpgradeStatus handshake.
- Keep submitted transactions in a bounded, expiring in-memory cache and queue broadcasts to ready peers.
- Answer requests for cached transactions; answer unavailable chain-data requests with empty results.

The relay process provides no state, nonce, balance, fee-market, execution, authenticated inclusion, or finality verification. Transactions may be invalid against the current chain even after local validation. Peer retention and delivery are not guaranteed. Restarting loses the transaction cache and queues.

Offline research modules separately check header-conditional transaction/receipt commitments and a [genesis-anchored first-epoch header experiment](docs/FIRST_EPOCH_HEADERS.md). They are not integrated into the relay and cannot track or confirm the live chain.

An additional [checkpoint bootstrap proposal and synthetic compatibility proof](docs/CHECKPOINT_BOOTSTRAP_DESIGN.md) investigates complete trusted snapshots. It does not implement a bundle importer or enable modern-head verification. Concurrent modern BLS verification remains blocked by a [known upstream cache issue](docs/BLS_CACHE_KNOWN_ISSUE.md).

A separate [canonical RLP process-isolation experiment](docs/CANONICAL_PROCESS_ISOLATION_RESEARCH.md) tests fixed synthetic context in fresh child processes. It has dedicated tagged CI coverage, but is not integrated into the relay and does not resolve its production BLS gate.

## Build and test

Use Go **1.26.11 or a newer supported security-patched version** with normal Go build prerequisites for the target platform. Dependencies come from the public Go module ecosystem. The module replaces `github.com/ethereum/go-ethereum` with `github.com/bnb-chain/bsc v1.8.2`. Go 1.27 users need **1.27.4 or later**, not 1.27.0–1.27.3, for the same HTTP security fix. See [the toolchain security note](docs/GO_HTTP_SECURITY_2026-11-11.md).

Run the checked Linux build from a Git clone or worktree at the intended commit.
GitHub source archives omit Git metadata. Versioned `go install …@version`
rejects the replacements required by this module. Neither is a substitute for
the checked build below.

```sh
go mod download
make build
./bin/bsc-relay --help
```

On native Linux/amd64, `make build` and the explicit `make build-linux-amd64`
entry use the same checked build path: Go 1.26.11, CGO enabled, GOAMD64=v1,
non-executable GNU_STACK and no writable/executable LOAD segment. Python 3,
Make, a C/C++ toolchain, `ar`, `file`, `readelf` and Git are required. Run
`go mod download` first: the checked entry disables module-resolution downloads
and never downloads a Go toolchain. Unsupported versions/settings fail rather
than falling back to an unchecked binary. See the [Linux build contract](docs/LINUX_BUILD.md)
for allowed settings, same-policy tests, failure behavior and current verification limits.

Other targets retain a development `make build` without Linux linker flags or
this ELF guarantee. Bare `go build` is also an unchecked development path, not
the recommended Linux artifact build; choosing it does not inherit the policy.
The broader security-patched Go versions above remain development prerequisites,
not an assertion that this narrowly qualified build entry supports every version.

The checked Linux delivery entry and same-policy loopback tests have a [source-bound hosted acceptance record](docs/HOSTED_ACCEPTANCE_2026_11_12.md); this is not production qualification. No public-network transaction broadcast success is claimed. A separate [isolated official BSC backend/txpool integration test](integration/officialtxpool/README.md) exercises signed transactions only over loopback P2P, including stateful rejection and reconnects.

## Run

```sh
./bin/bsc-relay --network mainnet
```

Defaults:

- HTTP API: `127.0.0.1:8787`, loopback only.
- P2P listener: `:30311`.
- Mainnet discovery: official BSC mainnet bootnodes.
- P2P identity: ephemeral node key, unrelated to wallet signing keys.

Use `--no-discovery` to disable discovery and repeat `--peer` to supply static enode URLs:

```sh
./bin/bsc-relay --network mainnet --no-discovery --peer 'enode://PUBLIC_KEY@HOST:PORT'
./bin/bsc-relay --network testnet --no-discovery --peer 'enode://PUBLIC_KEY@HOST:PORT'
```

Replace those illustrative enode values with actual peers. Testnet requires explicit peers; it does not use mainnet bootnodes. Network selection determines chain ID: mainnet 56 or testnet 97. Use `--help` for the complete implemented flags.

Only flags are accepted, not subcommands or positional arguments. Unexpected
leftover arguments fail startup rather than silently ignoring later flags. Use
`--no-discovery=false` to supply an explicit boolean value, not
`--no-discovery false`.

For an isolated status-only rehearsal, follow the
[loopback observation commands](docs/OPERATIONS.md#local-start-inspection-and-stop).
`--observe-only` disables HTTP transaction submission, not P2P networking.

Do not expose the HTTP API through a reverse proxy, tunnel, or public port forward. It has no authentication and this milestone disallows a remote API listener. The P2P listener is a separate network surface.

## HTTP API

### POST /v1/transactions

Body:

```json
{"raw_tx":"0x..."}
```

Supply a canonical, signed transaction for the selected chain. Sign elsewhere. Never send seed phrases, private keys, or wallet passwords to this process.

On accepted submission, HTTP 202 returns `hash`, `sender`, `queued_peers`, `duplicate`, and `stage` (`queued` or `cached`).

- `hash` is the locally calculated transaction hash.
- `sender` is recovered from the signature.
- `queued_peers` counts local peer queue admissions, not acknowledgments from the network. It can be zero.
- `duplicate` identifies an already cached submission; it is not an inclusion check.
- `stage: queued` means at least one local queue admission. `stage: cached` means a duplicate has no new eligible peer.
- With no ready peer, or if the Node is already stopping at admission, the request returns HTTP 503. A full cache or full eligible peer queues returns HTTP 429.
- Resubmitting a cached transaction can enqueue it to a newly connected peer. The same transaction is not repeatedly queued to the same peer within its TTL.

Request size and resource limits apply. Invalid or unsupported transactions are rejected. A successful HTTP response is not a receipt and provides no execution guarantee.

### GET /healthz

Returns process health and relay metrics. Health does not establish network delivery or a correct chain view.

### GET /readyz

Returns HTTP 200 if the snapshot reports a receive-capable peer, or 503 otherwise. Once the snapshot observes Node shutdown, it reports zero ready peers even if some sessions are still registered. Readiness does not prove peer honesty, chain synchronization, or transaction acceptance.

### GET /v1/stats

Returns the [frozen version-1 statistics contract](docs/OBSERVABILITY.md): eight
normally completed Submit outcomes and one separate HTTP concurrency-rejection
counter, with an independent random Node instance ID. It is not a complete HTTP
request count, globally unique transaction count or delivery/confirmation signal.
Stats does not change health/readiness JSON or admission behavior.

## Resource bounds

The transaction cache is bounded by 1,024 entries, 16 MiB, and a two-minute TTL. Each peer has a 64-item outbound queue. These are best-effort transport buffers, not durable delivery guarantees. Expiration, capacity limits, disconnects, and process exit can all prevent delivery.

Use the [experimental operator runbook](docs/OPERATIONS.md) for isolated local
startup, HTTP/backpressure triage, resource observation and rollback rehearsal.
See [production acceptance gates](docs/PRODUCTION_READINESS.md) before considering deployment.

## Offline evidence helper

`internal/evidence` checks complete transaction and eth/68 receipt lists against a supplied header's roots. Its result explicitly says the header was not authenticated. It is not wired to the relay or any confirmation API. See [the Stage 2 trust design](docs/VERIFIED_HEAD_DESIGN.md).

Near-capacity in-memory load tests and measured limitations are recorded in [performance checks](docs/PERFORMANCE.md).

[Unique-hash capacity and retention](docs/UNIQUE_CAPACITY.md) separates repeated
HTTP requests from new transaction intake, documents backpressure semantics, and
provides short local proofs plus an opt-in default-TTL experiment. The default
count/retention budget alone limits ideal long-run new cache lifetimes to about
8.53/s, regardless of how fast previously cached hashes can be resubmitted.

## Next stage

Stage 2 would require independently anchored ancestry and Parlia consensus verification, plus inclusion/receipt evidence and reorganization handling. Merely copying peer heads or requesting receipts is not independent verification. This is substantial separate work, not an enabled feature or a promised delivery date.

See [architecture](docs/ARCHITECTURE.md), [security](docs/SECURITY.md), [third-party notices](THIRD_PARTY_NOTICES.md), and the [CycloneDX SBOM](docs/SBOM.md).

## License

New relay source is GPL-3.0-or-later. See [LICENSE](LICENSE). BSC library components retain their upstream LGPL-3.0-or-later notices; see [COPYING.LESSER](COPYING.LESSER) and [THIRD_PARTY_NOTICES.md](THIRD_PARTY_NOTICES.md).
