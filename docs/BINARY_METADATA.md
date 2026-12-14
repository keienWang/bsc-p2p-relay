# Read-only relay binary metadata

## Purpose and scope

The default CI job runs [collect_binary_metadata.sh](../scripts/collect_binary_metadata.sh)
immediately after its [checked Linux build](LINUX_BUILD.md) and before the existing smoke test. The
collector inspects that same fixed `./bsc-relay` output. It does not build or
execute the relay, call `ldd`, change compilation/linker flags, upload a binary,
or access the network. The surrounding CI still performs its existing build,
tests and smoke test; the collector does not redefine them as read-only.

It prints the checked-out Git commit and tree, binary SHA-256 and byte count,
`file` output, Go build information/build ID, and the `readelf` version, ELF
header, program headers and dynamic entries. The CI run/job and runner image
identify the context. Because the build uses `-buildvcs=false`, the separately
recorded source SHA is CI context, not an embedded or independently attested
source-to-binary relationship.

Required tools are `git`, `sha256sum`, `stat` (GNU-compatible), `file`, `go` and
`readelf`. Missing tools or any failed command fail the step explicitly.
`GOTOOLCHAIN=local` prevents automatic Go toolchain selection/download.
The input must be a regular, non-symlink file before and after collection;
SHA-256, size and file identity/metadata must remain unchanged. These endpoint
checks detect observed drift in a controlled CI job. They are not an atomic
snapshot or protection against a hostile concurrent writer.

The complete metadata appears in the job log, without an uploaded executable.
Review the measured `PT_GNU_STACK`, all `PT_LOAD` flags, ELF type,
`PT_GNU_RELRO`, dynamic `BIND_NOW`/`FLAGS`/`FLAGS_1` and `NEEDED` entries together.
The collector records properties rather than imposing a hardening policy or
classifying linker warnings as vulnerabilities. A command failure or changed
input makes the collection incomplete; partial output is not a successful check.

## Historical observation versus a new measurement

The [targeted Herumi evidence](native-herumi/HERUMI_ARCHIVE_EVIDENCE.json)
records one earlier Go **1.26.10** linux/amd64, CGO-enabled executable with SHA-256
`63db65d60fa5f6728f01854053c056c402ea240b453f16d55538f1e9e8366491`.
Its inspected ELF had `GNU_STACK RW`, no writable/executable LOAD segment,
`ET_EXEC`, `GNU_RELRO`, and no `BIND_NOW`. Those facts apply only to that binary.

The Go **1.26.11** [main run 43226755439](https://github.com/keienWang/bsc-p2p-relay/actions/runs/43226755439)
for commit `fd52cc2ddcea7eb30a4bada576483cb832801690` built the relay and passed
its smoke test, but did not record final ELF metadata or a binary digest.
Its `static_code.o` missing `.note.GNU-stack` warning alone does not establish
the final executable's stack flags. The older result must not be extrapolated.
This collector is a way to obtain a **new, separately identified measurement**;
adding it does not establish a current ELF result until its job succeeds and
the output is reviewed.

Static ELF metadata does not establish whole-process dynamic memory permissions,
runtime JIT absence, vulnerability reachability, complete native source/license
coverage, reproducible compilation, resolution of the known Prysm BLS cache
issue, network interoperability, or production readiness.

## Comparing candidate builds and accepting a release file

The default hosted jobs for [`912d744c`](https://github.com/keienWang/bsc-p2p-relay/actions/runs/48015292006/job/147302771981)
and [`485fb8f4`](https://github.com/keienWang/bsc-p2p-relay/actions/runs/48126392902/job/147690415836)
recorded the same Linux amd64 file size (50,990,064 bytes) and SHA-256
`08ea414942fea19a79667427e2a440392bb5b621c297b1b72700eca6ebf6225f`
before and after metadata collection. Both jobs used Go 1.26.11 and the same
hosted runner image revision. There was no downloadable executable in the
second run. This is matching log evidence under those build conditions,
not a statement about other platforms or a released file.

### Go 1.26.12: hosted and independent build records are not interchangeable

The [default hosted job for `588bae4`](https://github.com/keienWang/bsc-p2p-relay/actions/runs/48726863497/job/149786369529)
and a separate Debian 13 Linux/amd64 build used the checked build entry at
commit `588bae4635fed9bf47bce5de374c780b8b6a76a5`,
tree `473310c8cc3507d34ed2106ad1c737c989aa6112`. Both inspected files
had a GNU_STACK of RW and LOAD flags R / RE / R / RW, but the file bytes differ:

| Build context | Bytes | SHA-256 |
| --- | ---: | --- |
| GitHub-hosted default test job | 51,020,448 | `414aef9994b100f35fa0c5483068150af07c46f58f5e348e4aff95771b1bface` |
| Independent Debian 13 verification | 50,998,048 | `2d2d9e401af39784f1ffad6e4a02ba3dcd1381e8d2abcab55fc0cac9e1f3b3e1` |

The checked build logs also record different native toolchains: the hosted
build used Ubuntu GCC 15.2.0 and GNU ld 2.46; the independent Debian build used
Debian GCC 14.2.0 and GNU ld 2.44. These are observed differences, not proof
that either tool explains the digest mismatch. Start a byte-for-byte comparison
with the same build image and native tools, not just the same Go version.

Use the digest from the matching build context when validating a file. These
results do not establish why the builds differ, cross-environment
reproducibility, or the identity of a downloadable release artifact.

For delivery, compute the SHA-256 and size of the **actual file being handed
off**, and retain its source commit and tree, build arguments, Go/C toolchain and
runner or image identity, and linked checks. Run metadata collection and smoke
checks against that same file. If another build produces a different digest,
keep the records separate. Compare toolchain, cgo/linker inputs, and build image
before interpreting the mismatch; passing smoke tests does not make the
different files interchangeable.

## Local contract checks

`python3 -m unittest discover -s scripts -p 'test_binary_metadata.py'` uses
isolated fake tools and temporary files. It needs no Go installation, ELF
execution, compilation or network. `bash -n scripts/collect_binary_metadata.sh`
checks shell syntax. Neither substitutes for hosted inspection of a real build.

The collector resolves the tree from its initial commit and checks HEAD again
after inspection. A changed HEAD fails collection even if the binary did not
change. This prevents mismatched commit/tree reporting; it does not attest that
the binary was built from that commit or detect every transient checkout change.
