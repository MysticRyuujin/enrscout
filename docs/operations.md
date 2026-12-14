# Operations

Deployment and runtime reference for running ENRScout: common crawler tuning flags,
the production checklist, and the fork-upgrade runbook. For measurement methodology
(warm-up, walker experiments, independent vantages, external comparisons) see
[measurement-operations.md](measurement-operations.md).

## Crawler flags (common)

`--advertiser-networks`, `--advertiser-port-base`, `--el-identities-per-network`, `--identity-dir`,
`--ip-stack auto|ipv4|ipv6|dual`, `--workers`, `--nodedb`, `--resolve-rate`,
`--fingerprint` / `--fingerprint-workers` / `--fingerprint-timeout`,
`--geolite-city` / `--geolite-asn`, `--snapshot-interval`, `--node-max-idle`,
`--target-dial-rate` / `--target-dial-burst`, `--verified-node-max-idle`,
`--max-collapse-pct` / `--min-current-nodes` / `--force-publish`, `--s3-endpoint`/`--s3-bucket`
(or `--out` for filesystem), `--log-level`, `--pprof 127.0.0.1:6060`. Isolated
interoperability tests can pair `--devnet-only` with `--devnet-force-unclassified`;
the latter must never be used for a public/global crawl. Run `--help` for the full set.

Each configured network uses `--el-identities-per-network + 2` ports starting at
`--advertiser-port-base`: one discovery UDP plus RLPx TCP port per EL identity, CL
discovery UDP, then CL libp2p TCP plus QUIC UDP. Advertiser keys persist as
`<network>-<layer>.key` and numbered copies in `--identity-dir`. Fingerprint
retries use jittered one-minute-to-six-hour backoff independent of DHT rediscovery.
Successful fingerprints are retained stale-while-revalidate: daily refresh failures
do not erase the last verified client, and only another successful probe replaces it.
Unverified leads age out after 24 hours by default, while verified identities use the
separate seven-day `--verified-node-max-idle` lifetime.
The API's bounded 0-10 `score` is discovery history, not fingerprint confidence: a
successful repeated resolution raises it, while a resolution failure reduces it.
Metrics expose bounded layer, direction, outcome,
disconnect-reason, status, queue, and attempt-count dimensions; use
`enrscout_crawler_fingerprint_nodes` for coverage and
`enrscout_crawler_advertiser_inbound_total` plus
`enrscout_crawler_fingerprint_disconnect_reasons_total` for admission diagnostics.
Post-quantum readiness (ethereum/network-specs#294) has two sources. `enrscout_crawler_enr_size_bytes`,
`enrscout_crawler_enr_pq_hash_overflow_nodes` and `enrscout_crawler_enr_key_nodes` describe the
published records at each publish. `enrscout_crawler_cl_connections_total` and
`enrscout_crawler_cl_identified_connections_total` count each libp2p connection by its key exchange:
the negotiated TLS group on QUIC (`X25519MLKEM768` is the hybrid post-quantum group), `noise` on TCP.
The crawler prefers the hybrid group in both roles. So a classical group on an inbound connection
means that the peer did not offer the hybrid group; on an outbound one, the peer did not choose it.
`--resolve-rate` limits discovery candidates fed to resolution, not packets. Active
EL and CL fingerprint dials additionally share per-target IPv4 `/32` and IPv6 `/64`
token buckets. Rolling seven-day HyperLogLog metrics are persisted in 169 hourly
buckets per crawler and methodology, and expose window bounds, configured error,
distinct yield, and re-observation ratios by protocol/family.

Manifest advancement is tied to the restored generation and `crawler_id`. Filesystem
storage and S3 services that implement conditional `PutObject` use atomic compare-and-swap.
Partial-S3 services may use `--s3-conditional-mode=verified`, which prechecks, writes,
and reads back the exact bytes; this mode is intentionally documented as non-atomic
across hosts and relies on the process-lifetime lock in the persistent identity directory.
Independent vantages must publish separate raw prefixes and be combined by an explicitly
versioned downstream merge.

Filesystem storage assumes its root is
trusted against concurrent local directory replacement; symlink checks are defense in depth.

`--probe-addr` enables a POST-only on-demand probe endpoint that dials the supplied
caller-provided ENR or enode. Normal address policy rejects private and special-use
targets, and `/probe` is not restricted to records already stored by the crawler. It requires a bearer token from `--probe-token-file` by default and must
not be exposed directly to the internet. `--probe-allow-unauthenticated` is an explicit
unsafe exception for an isolated local devnet. With `--devnet-only`,
`POST /probe?network=devnet` can force a TCP-capable unclassified test record into
the devnet matrix.

## Production checklist

- Terminate TLS and enforce request limits at an ingress or CDN.
- Isolate crawler egress from private control planes; keep pprof and `/probe` private.
- Use prefix-scoped object permissions, durable versioned storage, and one writer per
  manifest prefix.
- When increasing the schema version, deploy snapshot readers before the crawler writer.
  Supported older generations are upgraded at read time; routine additive changes do
  not require deleting the manifest or Parquet history.
- Route dual-stack discovery UDP and the passive RLPx TCP port, then alert on readiness,
  snapshot age, publish failures, and count collapses.

See [SECURITY.md](../SECURITY.md) for the complete trust-boundary model.
Long-running warm-up, walker, multi-vantage, longitudinal, and external-comparison
procedures are defined in [measurement-operations.md](measurement-operations.md).

## Fork-upgrade runbook

Before every scheduled execution fork, make the activation part of the network's EL schedule.
If the pinned go-ethereum already carries it, nothing is needed. Otherwise add an entry to
`elScheduleOverrides` in `internal/netconf/netconf.go` (fork name without "Time", such as
`Amsterdam`, and the activation timestamp). A go-ethereum upgrade is not required. When a later
go-ethereum upgrade carries the fork, `TestELScheduleOverridesAreStillNeeded` fails; delete the
entry in that upgrade. Before every consensus fork or blob-parameter-only transition,
update and verify `internal/netconf/consensus.go`. Deploy before activation and confirm
the advertiser `eth`/`eth2`/`nfd` values and API `fork_evaluated_at` boundary tests.
If these tables lag, current classification collapses toward lagging peers and the
current-node floor and collapse guard freeze the manifest rather than publishing the bad generation.
Because currency requires the exact current fork ID, a lagging table now reads the *entire*
layer as stale rather than a subset, so deploying late is a hard failure, not a degradation.
Expect a transient dip at every activation even when the deploy is correct: peers advertise
their synced head, so all of them read stale until they re-publish past the boundary. One or
more publishes may quarantine with `collapse_current` and then recover on their own;
`--force-publish` forces a single cycle through if a stale snapshot is worse than the dip.
`TestForkHeadBlockCoversConfiguredBlockForks` deliberately fails when a geth upgrade
adds a configured block-numbered fork beyond `forkHeadBlock` (`internal/netconf/netconf.go`); it does not track
the live chain head. Advance that constant with the dependency upgrade. Timestamp
forks use the request evaluation time and need no head guess.

### Fork tracker and client release table

The fork tracker (`/forks`, `GET /api/v1/forks`) follows each network's next scheduled fork on its
own, and keeps an activated fork for 14 days (`netconf.ForkTrackingGrace`). Readiness counts come
from the fork schedule that each node advertises. The client release table only labels versions.

When a fork is scheduled:

1. Add one release file entry per client for that network and fork, with no release yet. The
   file is the one named by `--fork-file` (format in the README, "Client
   release table"). It needs no ENRScout release.
2. If the upgrade pairs an EL and a CL fork under a new common name, add the pair to
   `combinedForkNames` in `internal/netconf/readiness.go`.

As each client ships a release that carries the schedule:

1. Confirm the schedule in the tagged source or the release's chain configuration. A release note
   alone is not proof.
2. Set `fork_time` to the activation you checked against, and add the version to `min_versions`.
   A release candidate goes in `prerelease` instead. A release candidate with fork fixes after a
   fork-ready release goes in `prerelease` beside `min_versions`, with `prerelease_url`. The page
   shows it in the Latest column. A backport to an older release line gets its
   own floor in `min_versions`. A later release on a line already listed does not change the
   floor. Set it as `latest` and `latest_url`, so the page recommends it for its fixes.
3. Edit the release file. Comment each entry with where you verified the schedule. The API reloads
   it on its next snapshot refresh. The file is the whole table, so keep every entry for every
   tracked fork. The API refuses to start when the flag names a missing or invalid file. A file
   removed or broken while the API runs is only logged; the table already loaded stays in use.
4. After a fork leaves the tracker, its entries no longer show. Delete them when convenient.

### Cancelling a scheduled fork

A fork can be called off after clients have shipped releases that schedule it, as Hoodi
Glamsterdam was on 2026-10-22 (eth-clients/hoodi#33, AllCoreDevs Execution #248). A node on such a
release forks away from the network at the time the fork would have activated. Cancel it in the
operator fork file, the file named by `--fork-file` on the crawler, the DNS publisher and the API.
It needs no ENRScout release.

1. Add a `cancelled_forks` entry with the coordinates of the compiled schedule: the EL fork name
   and time, and the CL fork name, epoch and version. A blob-parameter-only fork also needs its
   `max_blobs`. A typo stops startup, because each coordinate must match the compiled schedule.
   After an upgrade drops the fork from the compiled schedule, that check cannot run: startup logs
   the entry as `tracking only` and keeps tracking the fork from the file's coordinates.
2. Add a `notices` entry: the severity, a title, a plain-text body, and links to the config change
   and the call that decided it. It shows on the Forks page and as a strip on every page.
3. Restart the crawler, the DNS publisher and the API. Cancellations apply only at startup; notice
   and release edits hot-reload in the API. If a reload finds changed cancellations, the API keeps
   the startup set, logs `cancelled forks changed`, and sets `enrscout_fork_file_restart_required`.
   It rejects a change that would fail at startup.

After the restart:

- The schedule drops the fork, and our advertisers stop announcing it.
- The Forks page tracks the fork as cancelled until 14 days after its time. There, ready means
  unscheduled.
- Within two publish intervals of the time, the DNS publisher publishes only nodes that no longer
  schedule it. After the time, it excludes them.

As clients ship releases without the schedule, add their first version to `unscheduled_in` on the
existing release entry. Versions from `min_versions` up to that floor read as affected. A fix that
ships only as a pre-release (`30.0.1-rc.2`) is allowed: the floor compares its core version, and nodes
on a pre-release build keep the dev build label. Set `latest_url` to link the "Fixed in" cell, and
leave `latest` out for a pre-release, since `latest` must be a release that meets `min_versions`.

Delete the cancellation only when both hold: the time plus 14 days has passed, and no deployed
binary still compiles the fork (go-ethereum and `internal/netconf/consensus.go` both dropped it).
Otherwise a restart brings the cancelled fork back as canonical.

If a fork is rescheduled, update the fork schedule first. The fork keeps its name, so a
`cancelled_forks` entry for the old time stops startup once the new schedule is compiled. Delete that
entry and its notice in the same deploy. The old time must be more than 14 days past: a cancellation
matches its fork by name, so the old and new times cannot be tracked side by side. A CL node that
activated the fork at the old time can advertise the new post-fork digest, because the digest
depends on the fork version and blob parameters, not the epoch. After the new time it reads as
current. The EL fork id includes the time, so EL nodes are not affected. Entries verified against
the old time then show as outdated, and their labels stay hidden until each one is checked again and its `fork_time`
is updated. The trend chart restarts too: the API withholds history recorded against the old
time, and the crawler starts a new series on its next point.

The trend chart reads `<prefix>/state/readiness/<network>/<fork>.json`, which the crawler appends to
every 15 minutes, and on every publish within 3 hours of activation. History starts when a crawler
that knows the fork first publishes, so deploy the fork schedule early. The object inherits the
single-writer rule of its prefix. The API caches this object for one point interval, independently
of its live readiness counts.

Within 1 hour of a tracked activation, the crawler publishes every minute when
`--snapshot-interval` is longer, so the Forks page shows the cutover as it happens. Outside that
window the configured interval applies. A collapse of the current-fork count across a scheduled
activation does not quarantine the publish, because every row keeps its pre-fork id until the
crawler sees it again; the crawler logs a warning and the total-count guard still applies.
