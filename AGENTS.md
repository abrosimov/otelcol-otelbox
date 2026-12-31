# AGENTS.md

This file is the repository-specific operating contract for coding agents.
Inspect current files and tests before changing them; do not treat this document
as a substitute for evidence.

## Authority and workspace discipline

The user controls scope and external effects. Reviews and diagnoses are
read-only unless a change is requested. Preserve dirty-worktree changes, keep
edits scoped and never commit, push, publish, deploy or connect to a managed
host without explicit authority. Persisted documentation and comments use
British English.

## Repository boundary

This repository builds one OCB collector binary for three roles—`edge`,
`gateway` and `host-agent`—and owns the reference profile for each role. It owns
no Ansible, service units, launchd agents, Compose deployments, secret stores or
machine-local rendering. Those live in `devbox-setup` and
`remote_server_setup`.

The repository is `abrosimov/otelcol-otelbox`; repository, binary, image,
formula and release assets all use `otelcol-otelbox`. Bare `otelbox` names the
wider telemetry estate, except for the historical Homebrew tap label:
`brew install abrosimov/otelbox/otelcol-otelbox`.

`internal/exporters/` contains thin wrappers around the pinned standard OTLP
gRPC and HTTP exporters. The wrappers own the persistent queue and retry sender,
disable those layers in the inner exporter and reclassify only authentication
failures and server errors. `test/harness/` remains a separate, stdlib-only Go
module that drives the built binary from outside.

## Map

| Path | Purpose |
| --- | --- |
| `builder.yaml` | OCB manifest. `dist.version` is the only artefact-version source; `gomod` pins identify upstream. Its one `replaces` entry carries a forked exporterhelper persistent queue; its comment states why and when it goes. |
| `renovate.json5` | Extends the fleet preset. Dependency policy lives there, not here. |
| `internal/exporters/` | OTLP exporter auth-retry adaptations and unit tests. `UPSTREAM_VERSION` states the Collector release each wrapper adapts. |
| `internal/processors/spandedup/` | The `span_dedup` processor and unit tests: drops a span the next consumer already accepted, with its index in a storage extension or in memory alone. Its `go.mod` joins the dependency set `manifest resolve` checks. |
| `config/{edge,gateway,host-agent}.yaml` | Three complete, independently loaded role profiles. |
| `docs/` | The documentation vault, laid out under the kadmos template and selected by the root `.vault-root`. `docs/PROJECT_AGENTS.md` states its placement rules. `reference/` holds the role, redaction and adoption notes and the edge self-telemetry contract that desktop consumers read, edited in place with the profiles; `reference/redaction.md` is the canonical redaction carrier and threat boundary. `roadmaps/` holds the roadmap and deferred tasks. |
| `tools/ci/` | Tested Go checks for manifest resolution, shared regions, built-binary contents and OCI runtime readiness, and the exporterhelper fork re-base. |
| `test/harness/` | Delivery, routing, authentication, crash durability and recipient-coupling tests. |
| `test/config/` | CI-only overlays and backend doubles. Merge semantics remain load-bearing here. |
| `Dockerfile` | Packages the CI-built Linux binary into `scratch`; never compiles. |
| `Formula/otelcol-otelbox.rb` | Homebrew installation channel; release literals are CI-owned. |
| `.github/workflows/otelcol-otelbox.yml` | Build, prove and publish graph. |
| `.github/workflows/redaction-conventions.yml` | Weekly and on-change check of the redaction key list against the current semantic conventions; separate so a scheduled run can never publish. |
| `.github/workflows/exporterhelper-fork.yml` | On a pull request moving the core pin, re-bases the exporterhelper fork onto it through `otelbox-ci fork rebase`, pushes it and reports the replacement line; separate because it holds the fork's write token. |

## Role contract

```text
edge        loopback OTLP -> origin -> redaction -> WAL -> one gateway
gateway     authenticated OTLP -> redaction -> eligibility -> WAL per recipient/signal -> N recipients
host-agent  host/journal/self telemetry -> redaction -> WAL -> gateway
```

A consumer loads exactly one profile:

```console
otelcol-otelbox --config config/<role>.yaml
```

There is no base layer and no `config/examples/` compatibility surface. Blocks
between `# >>> SHARED` and `# <<< SHARED` are intended to be one text in all
three profiles, comments included. Edit every copy and run the Go shared-region
check from the verification section.

Profiles demonstrate a contract; they are not mirrors of a current deployment.
Values naming a bind address, neighbour, credential file, storage root or disk
budget are deployment data and use `${env:...}`. Literal component names,
pipeline order and role-owned ports are repository conventions.
Bind-address references carry loopback defaults. A deployment must opt into a
wildcard or routable listener explicitly.

## Environment semantics

An unset `${env:NAME}` logs a warning and expands to an empty value; decoding
may then produce the target type's zero value. It is not a named load error.
Consequences include unlimited `file_storage.max_size`, no sender splitting for
`batch.max_size`, unlimited `max_concurrent_streams`, and `false` for booleans.
A zero `queue_size` is rejected by validation.

Every numeric and boolean reference must therefore carry a `:-default` unless
zero is deliberately safe and documented. Defaults apply only when a variable
is absent, not when it is exported empty. Whole-value references retain the
YAML-parsed type; embedded references such as `${env:OTELBOX_BIND_HOST}:<port>`
are strings.

`OTELBOX_STORAGE_DIR` uses `/dev/null/OTELBOX_STORAGE_DIR-is-required` as an
invalid absent-value sentinel, so validation fails instead of accepting a WAL
under `/`. A consuming deployment must also reject exported-empty required
strings before starting the collector because an empty value bypasses defaults.

If a required string reference is added, supply a non-secret dummy in the
workflow's validation invocation. Expansion traverses the merged map even when
the referenced component is not wired by the final pipeline.

## Persistence before acknowledgement

Every network exporter has a bounded `file_storage` sending queue. The gateway
sets `block_on_overflow: true`: its producer is an edge or host agent whose own
WAL keeps retrying. The edge sets it to `false`: blocking held a producer's
request until the producer's own export timeout cancelled it, and an SDK then
drops the batch without retrying, whereas an immediate gRPC `Unavailable` /
HTTP 503 is retried. `TestEdgeRefusesAtFullQueueWithARetryableStatus` guards
it. The host agent sets it to `false` too: scrapers cannot be back-pressured, so
blocking would lose subsequent collection cycles while retaining the current
item. Edge and host-agent WALs protect a bounded outage and the deployment must
alert before capacity, through an out-of-band watcher because the in-band
signals queue behind the outage. Edge and gateway send their own metrics
(`metrics/self`) on a separate non-blocking exporter and WAL, so a full main
queue does not also refuse the signals that report it.

Every network exporter sets `storage_compression: zstd`, a key of the
wrappers in `internal/exporters/`: they wrap the upstream queue encoding so
items are stored as zstd frames, and the forked exporterhelper counts a
persistent item at the bytes it stores, so under `sizer: bytes` `queue_size`
counts stored bytes, the unit `file_storage` `max_size` caps. The wrappers own
the zstd dependency; exporterhelper takes none. Keep `max_size` at least
max(1.5 × `queue_size`, `queue_size` + 256 MiB). The relative margin covers
bbolt overhead; the absolute one covers bbolt's 16 MiB growth step and the
multi-MiB contiguous runs that rewriting the queue metadata needs, because the
metadata key shares B-tree leaves with large items. A storage at its cap no
longer deletes an item whose dispatch it cannot record, but reads and deletes
then fail until space returns, so the queue stalls: the cap is a stall, not a
loss, and the margin exists to keep the queue, not the storage, refusing first.
Keep each `compaction.directory` on the WAL's own filesystem: across devices
filestorage falls back to truncate-and-copy without fsync.

Do not put the `batch` processor in a role pipeline. In the pinned upstream, it
sends into an internal channel and returns success; a later downstream failure
is logged rather than returned. Placing it before a persistent exporter therefore
allows a receiver to acknowledge data held only in memory. Sender batching
belongs inside `sending_queue.batch`, after persistent enqueue. The batch
processor is deliberately not linked, so returning it to a rendered role fails
validation rather than silently weakening durability.

`TestEdgePersistsAcceptedDataBeforeAcknowledgement` is the regression guard: it
accepts a record with the gateway down, kills the edge with SIGKILL, reopens the
same WAL and requires delivery after recovery. Do not weaken the kill into a
graceful shutdown.

`TestGatewayPersistsSelectedTraceBeforeAcknowledgement` applies the same
boundary to the selected-traces HTTP recipient. Eligible records are required
by the all-signal recipient set and that additional recipient.

`TestGatewayPersistsOrdinarySignalsBeforeAcknowledgement` applies the boundary
to the signal-specific log, metric and trace gRPC WALs in one forced restart.

## Authentication and transport

The gateway authenticates every OTLP request through one
`bearertokenauth/ingest` allowlist. It holds one bare token per line; text after
the first whitespace is ignored upstream, but the repository contract forbids
whitespace and comments so audits cannot disagree with the runtime. An empty
reload retains the previous tokens; revoke the last client by replacing it with
a non-client token, never by truncating the file. Edge and host agent use
`headers_setter/gateway`, whose file contains the complete `Bearer <token>`
value and cannot carry a trailing comment.

The selected-traces HTTP exporter uses another `headers_setter` instance. Its
authorisation file and arbitrary protocol header are generic deployment inputs;
concrete backend names, paths, credentials and versions do not belong here.

Outbound OTLP exporters retain secure TLS defaults. A deployment whose
neighbour deliberately speaks plaintext adds `tls.insecure: true` to its
rendered configuration. The gateway profile leaves inbound TLS termination to
the deployment, but a bearer token must never cross an unencrypted network.
The integration overlay mints a CA and leaf per run and verifies the
edge-to-gateway leg; backend doubles explicitly opt into plaintext.

Edge and host agent may also present a client certificate on that leg through
`OTELBOX_UPSTREAM_TLS_CERT_FILE` and `OTELBOX_UPSTREAM_TLS_KEY_FILE`. This is
the one place where an absent value is deliberately safe rather than a fault:
empty means no certificate is offered, so a deployment tunnelling the leg keeps
working unchanged. Exactly one half of the pair is a named load error; a
configured path that does not resolve is not, and fails the exporter at start
instead. `OTELBOX_UPSTREAM_TLS_RELOAD_INTERVAL` carries a bounded default
because `configtls` defaults to never reloading, which would pin a process to
the material it started with — the pair is polled and re-read at the next
handshake, not watched by fsnotify as the header file is. The gateway profile is unchanged: mTLS
terminates on whatever front end a deployment puts before it.

Edge and host agent ping the gateway every 30 s (`keepalive` on their
exporters, `permit_without_stream: true`), so a connection that died without a
reset is replaced within 40 s rather than after the kernel's retransmission
timeout; an attempt's `timeout` cancels the request, not the connection. The
gateway's gRPC receiver permits that through `keepalive.enforcement_policy`
(`min_time: 10s`); without it grpc-go answers with GOAWAY `too_many_pings`.
Recipient exporters set no keepalive, because their peer's policy is unknown.

Edge and host agent compress the gateway leg with `zstd` through
`OTELBOX_UPSTREAM_COMPRESSION`. That choice is scoped to legs whose far end is
this same binary: a gRPC client may only select a codec registered in the server
it dials, and registration follows the peer's build rather than its
configuration. The gateway's recipient exporters therefore keep `gzip`, whose
peer is a third-party backend, and a change there needs that backend's own
evidence. An unrecognised codec is refused by name at load. Compression level is
not configurable because the persistent-queue wrapper in `internal/exporters/`
does not carry `compression_params`. The codec is orthogonal to the sizing
invariants: the sender batch counts uncompressed bytes, the queue counts its
own stored zstd bytes and `max_recv_msg_size_mib` bounds the decompressed
message.

Changing either authenticator, file format, header, receiver `auth:` block or
TLS overlay requires the full harness. A process and `/status` can remain green
while every export is rejected.

Every outbound exporter enables `retry_on_auth_failure`. gRPC
`Unauthenticated`/`PermissionDenied` and HTTP 401/403 responses retain the
request and retry after `${env:OTELBOX_AUTH_RETRY_INTERVAL}`, whose default the
profiles carry. It is a separate, far longer interval than the exporter's
transient backoff, which the profiles also state. The watched credential file
is read again before a later attempt, so replacing it can drain the queue
without restarting the Collector.

Every outbound exporter also enables `retry_on_server_error`. The pinned
exporters call HTTP 5xx, gRPC `Internal`/`Unknown` and gRPC `ResourceExhausted`
without `RetryInfo` permanent, so one transient recipient failure dropped
admitted data. The wrapper returns those to the ordinary backoff; the HTTP
wrapper reads the status code from the upstream error message, which
`TestClassifyErrorReadsTheUpstreamMessage` holds to the pinned release, and the
gRPC wrapper keeps grpc-go's message-size refusals permanent by their message,
which `TestClassifyResourceExhaustedReadsTheUpstreamStatus` holds. A recipient
that fails deterministically holds its queue until the deployment's queue alert
fires. Every outbound exporter also enables `retry_on_client_error`: the pinned
exporters call every other HTTP 4xx except 429, and gRPC `NotFound`,
`FailedPrecondition` and `Unimplemented`, permanent, so an ingress answering
404 or 408 mid-rollout dropped admitted data. Those describe the route or the
recipient, not the payload, and return to the ordinary backoff. Refusals of
the payload itself — HTTP 400, 409, 413 and 422, gRPC `InvalidArgument` and
`AlreadyExists`, and an oversized gRPC message — remain permanent so an invalid
payload cannot pin a queue forever. `TestRecipientHTTP500IsRetriedUntilDelivered`
and `TestRecipientRouteRefusalIsRetriedUntilDelivered` are the regression
guards.

The gateway's OTLP/HTTP listener sets `read_timeout` and `write_timeout` to
zero. A body still arriving at a read timeout is answered with HTTP 400, which
an SDK drops; an enqueue that waits past a write timeout persists but is never
acknowledged. `TestGatewayHTTPIngressWaitsForASlowBody` and
`TestGatewayHTTPIngressAcknowledgesALateEnqueue` hold both; bounding slow
clients belongs to the deployment's front end.

Delivery is at least once. If a recipient accepts a request but its success
response is lost, retry can duplicate it; exactly-once delivery requires a
recipient-side idempotency contract that this transport does not own. The
gateway's `span_dedup/selected_traces` removes replays and upstream re-sends
before the selected-traces queue, never that queue's own resend. Its
invariant is that a span is remembered only after the next consumer accepted
it; `TestSelectedTraceRefusedByAFullQueueIsNotRemembered` guards it.
`span_dedup/traces`, in memory only, removes the copies fan-out makes on the
ordinary trace branch while a request is retried against a full
selected-traces queue; `TestGatewayRetriedMixedRequestReachesTheOrdinaryRecipientOnce`
guards it. A span seen again is refreshed, so retention counts from its last
arrival.

## Redaction boundary

`redaction/secrets` is a bounded credential deny-list, not a general PII or
arbitrary-payload guarantee. It covers resource, scope and record/datapoint
attributes; span and event attributes; scalar log bodies by value; and
structured log bodies recursively. It does not inspect span/event names, span
links, metric identity fields, exemplars or nested map/slice attribute values.
`redact_all_types` stays false because a nested match would coerce the complete
structured attribute to a string. A blocked key masks a value of any type;
`ignored_keys` exempts the exact semantic-convention token-usage keys, and
`otelbox-ci redaction check`, run by the `redaction-conventions` workflow,
holds that list to the current OpenInference and GenAI conventions. A new
exemption or a deliberate exception (`tools/ci/redaction-exceptions.tsv`)
needs the same harness evidence as a pattern change.

The canonical carrier and threat boundary is `docs/reference/redaction.md`. Producers
must source-sanitise unstructured text and must not place secrets in uncovered
carriers. `summary: info` supplies record-local masked counts, never key names;
it is evidence that a rule fired, not proof that no secret escaped. The harness
attributes edge and gateway redaction independently across logs, traces and
metrics. On Linux it also proves generic host-agent startup, but target-host
collection remains deployment acceptance evidence.

Changing key/value patterns, summary behaviour or processor placement requires
the shared check and full harness. Every new value pattern needs a positive leak
case and benign preservation cases; do not widen it with ordinary fragments
such as `api`.

## Role-specific facts

### Edge

- OTLP listens on `${OTELBOX_BIND_HOST}` over both gRPC and HTTP. Each role
  owns a distinct self-metrics port; read the ports and the ingest and sender
  batch caps from `config/edge.yaml`. The edge cap is the lowest of the three,
  because its producers are local.
- One persistent gateway queue refuses on overflow with a retryable status and
  retries indefinitely.
- `resource_detection` stamps the local origin before redaction.
- `host_metrics/storage` reports filesystem usage and utilisation through
  `metrics/self`. It is the only volume-space signal on macOS, where the host
  agent cannot run; `TestEdgeReportsStorageVolumeSpace` guards it.
- `transform/langfuse_native` sits between `resource_detection` and
  `redaction/secrets` on the `traces` pipeline alone. It writes
  `langfuse.user.id` and `langfuse.trace.tags` as SPAN attributes, which is the
  only place Langfuse reads those two from. Tags are a comma-separated string,
  not a slice: `redact_all_types: false` does not inspect slices, so an array
  would evade the deny-list every other attribute passes. `set` overwrites, so
  a pipeline fed by a Langfuse SDK must not carry this instance.

### Gateway

- One authenticated OTLP receiver serves both gRPC and HTTP on role-owned
  ports, deliberately not the default OTLP pair the edge uses. Ports and the
  ingest cap are in `config/gateway.yaml`; the cap is above the edge's because
  the gateway receives already-batched traffic.
- Each logical all-signal recipient has one exporter, storage extension and WAL
  per signal, permitting independent queue and disk budgets.
- The reference represents one all-signal gRPC recipient with the
  `otlp_grpc/{logs,metrics,traces}` triplet and adds one traces-only HTTP
  recipient selected by `otelbox.telemetry.class=llm`. Deployments render a
  uniquely named triplet for every required all-signal recipient.
- Fan-out is synchronous. A stopped recipient is isolated while its queue has
  headroom; once that blocking queue fills, backpressure reaches ingest. The
  healthy exporter may already have accepted the current record before the
  request blocks, so do not assert on exporter ordering.
  `TestRequiredRecipientCouplingUnderQueuePressure` proves both states and that
  a full log queue does not block the separate metrics and traces queues.
- Concrete recipient authentication and protocol values stay in the consuming
  deployment.

### Host agent

- `host_metrics`, `prometheus/host` and selected `journald` units feed
  metrics/log pipelines; the self-metrics port is in `config/host-agent.yaml`.
- The journald cursor and outbound queue use distinct storage extensions.
- `journald` executes `journalctl`, so this role cannot run from the published
  `scratch` image.
- Container statistics are omitted until a constrained rootless Podman API or
  a cgroup/systemd-unit alternative is designed and tested.
- The `process` scraper is deliberately disabled. It combines privilege gaps,
  unbounded per-PID series and credential-bearing command lines. Do not enable
  it by merely deleting PID attributes: that creates a single-writer violation.

## Component names

Use the canonical component types of the Collector release the manifest pins.
In current profiles these include
`otlp_grpc` and `otlp_http` for exporters, `resource_detection`, `host_metrics`,
`filter`, `transform`, `file_storage`, `healthcheckv2`, `headers_setter`,
`bearertokenauth`, `prometheus` and `journald`. The OTLP receiver remains
`otlp`. `health_check` is a separate, unlinked component, not an alias.

Before introducing any multi-word type, inspect that component's pinned
`metadata.yaml` for `type` and `deprecated_type`. Deprecated aliases may still
load and conceal adoption drift.

## Version and release flow

`builder.yaml`'s `dist.version` is this artefact's semantic version:

- major: a consumer must change its role configuration;
- minor: linked capability grows without obliging consumers to change;
- patch: same component/configuration contract rebuilt.

Upstream module versions never appear in the artefact version. The workflow
derives OCB's version from the one release every v0 core `gomod` pin names,
and rejects any other v0 core pin, `UPSTREAM_VERSION` file or wrapper v0
Collector requirement that disagrees. Stabilised core modules, such as
`otlpreceiver` from v0.167.0, are published only on the v1 line: every v1 core
pin and every v1 wrapper requirement must name one other release. The one
tolerance is contrib, which cuts patch releases on an unchanged core: every v0
contrib pin must name one release, on the core pin's minor line and at or above
its patch, and every stabilised v1 contrib pin must name one contrib release.
Go is pinned exactly — never to a range — in the workflows' `setup-go` steps,
which are the one place to read or change it, and every step carries the same
version. The exact pin exists because a Go
patch release once mislinked this generated collector while the next patch built
the same manifest successfully. The pin moves like any other dependency, on a
green build.

Renovate owns every dependency and toolchain move, through the fleet preset
`renovate.json5` extends. Quarantine, grouping, digest pinning, security
handling and automerge are decided in that preset. The one local addition is
the Collector contract the preset cannot know: regex managers for the
`builder.yaml` pins and `UPSTREAM_VERSION` files, and a single group for every
core and contrib Collector module, so one upstream release arrives as one pull
request that `manifest resolve` can accept. Because contrib tags its release
after core and release age is judged per package, core modules also age two
days longer than the preset's week, so the core pin moves last: the branch
briefly carries contrib alone, which the check rejects, and is complete before
the fork re-base and its human commit, which would stop Renovate from adding
the missing half. A green pull request merges itself: the build, the contract
checks, profile validation, the harness and both image checks are the review,
and merging publishes nothing while `dist.version` is unchanged. Do not raise a dependency by hand ahead of it, and do not add a
local override or a human gate in front of a check that already has a verdict.

This repository declares its direct dependencies: the `require` blocks of
`internal/exporters/*/go.mod` and `internal/processors/spandedup/go.mod`, and
the `gomod` pins above. Raise a version there
and the generated module follows, because selection takes the maximum across the
graph. A transitive dependency of an upstream component is not this repository's
to pin. `replace` is forbidden — a version-form replacement overrides minimal
version selection in both directions and downgrades as readily as it raises,
reporting nothing when it does. Only a human adds one. The one a human added
forks exporterhelper's persistent queue (size accounting, dispatch durability
and stored-byte sizing); it sits in `builder.yaml` and in both
`internal/exporters/*/go.mod`, and its `builder.yaml` comment states why, the
re-base on every Collector bump and the removal condition. `manifest resolve`
rejects a replacement not based on the upstream pin or absent from an
adaptation module that requires the replaced module, so a Collector pull
request fails until the fork is re-based. Renovate leaves the fork's version
alone; moving it is part of that re-base. The `exporterhelper-fork` workflow
performs the re-base on that pull request, pushes the fork branch and writes the
replacement line to its summary. A human puts the line in the three files, runs
`go mod tidy` in both adaptation modules so their `go.sum` follows, commits
them together, and re-bases by hand when the workflow reports a conflict.

The image scan rejects a fixable HIGH or CRITICAL finding in the built binary.
Where it names a module this repository declares, raise it there. Neither the
scan's severity nor its unfixed filter is widened to make a report go away.

Never create a release tag manually. A default-branch workflow run publishes
`v<dist.version>` only when neither that release nor an orphan tag exists. Build
and test jobs are always ungated; image, release and formula publication are
additionally gated on a new version, default branch and non-PR event. Versioned
release assets and GHCR tags are immutable. To rebuild a version, deliberately
remove its release/tag and exact-version image before dispatching the workflow.

Published assets are two native binaries with bare-hex checksum files, an
archive containing exactly the three role profiles, `image-digest.txt`, and one
exact-version GHCR image with no `latest` tag. Every downstream job consumes
the build artefact rather than rebuilding it.

Image release readiness is a separate claim from binary, profile and harness
readiness. Hadolint is static analysis, and `components` inventories the linked
binary without proving that the packaged runtime can traverse its rootfs. The
Go-owned image smoke must load a configuration from `/etc/otelbox`, load the
system CA bundle and answer readiness as the non-root user the Dockerfile
declares, under the runtime restrictions. Run it against both the locally built image before
push and the immutable registry digest after push, following build -> boot ->
probe -> kill with unconditional cleanup. A release depends on both image
checks.

The formula job rewrites its version, tag URL segments and two checksums after
publication, verifies the resulting literals, commits and pushes. Do not
hand-edit those literals or reformat their one-literal-per-line shape. The
formula installs no service. `devbox-setup`-managed workstations use the
playbook-owned binary and launchd agent, not Homebrew.

## Verification

Build with the OCB version `manifest resolve` derives from the manifest and the
Go version the workflow's `setup-go` steps pin, then run:

```console
go -C tools/ci run ./cmd/otelbox-ci binary check \
  --binary ../../_build/otelcol-otelbox --manifest ../../builder.yaml
go -C tools/ci run ./cmd/otelbox-ci shared check \
  ../../config/edge.yaml ../../config/gateway.yaml ../../config/host-agent.yaml
go -C tools/ci run ./cmd/otelbox-ci image smoke \
  --image <tag-or-digest> --config ../../test/config/image-smoke.yaml
./_build/otelcol-otelbox validate --config config/<role>.yaml
```

Then run the harness with the flags the workflow's "Run the end-to-end harness"
step uses, pointing `-otelcol-binary` at the binary just built. Those flags
live there alone; a second copy of the timeout would drift from it.

Supply every required role environment value for `validate`. Run host-agent
validation on Linux because the journald receiver rejects other operating
systems during component construction. Validation does not start receivers or
exporters. The full harness proves edge/gateway delivery, redaction,
authentication backoff and live credential recovery, selected-trace routing
and headers, persistence across SIGKILL, token replacement, client-certificate
enforcement and in-place certificate replacement on the gateway leg, and
recipient coupling under pressure. On Linux it also starts the complete
host-agent profile and requires health and self metrics; target-host
permissions and collection remain deployment acceptance evidence.

`resource_detection`'s system detector and every `host_metrics` scraper read
boot time during startup. A command sandbox may deny that read and report
`getting boot time: operation not permitted`; this is an environment failure,
not a configuration failure. Run the delivery/durability tests outside that
sandbox. Smoke checks and `validate` are safe inside it.

Also run proportionate static checks for any changed surface: `go vet` and
`go test` for the harness, `shellcheck` for shell, `actionlint` for the workflow,
`hadolint` plus an image smoke test for Docker, `ruby -c`/Homebrew checks for the
formula, YAML parsing, and `git diff --check`. Never suppress a failing lint or
test.
