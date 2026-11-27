# Eurosky fork

This is Eurosky's fork of [bluesky-social/indigo](https://github.com/bluesky-social/indigo). We track upstream closely and keep our own changes small.

## Branches

- **`eurosky`** (default): upstream plus our changes. Work here: branch off it and open PRs into it.
- **`main`**: an exact mirror of `upstream/main`. Never commit to it; [sync-upstream.yaml](.github/workflows/sync-upstream.yaml) fast-forwards it.

Merge methods:

- **Our PRs:** squash, so each change lands as a single commit that can be reverted on its own.
- **Sync PRs** (`sync/upstream-*`): **Create a merge commit**. Never squash or rebase them: that drops the upstream ancestry, and the next sync conflicts on everything.

The branch was rebuilt on 2026-09-23 as upstream `main` plus the commits listed below; the previous `main` and `eurosky` are kept as the `archive/main-2026-09-23` and `archive/eurosky-2026-09-23` tags.

## CI and images

- [golang.yml](.github/workflows/golang.yml) (upstream's build, test and lint) runs on PRs and on pushes to `eurosky`.
- Container images are built by the `container-*-ghcr.yaml` workflows on pushes to `eurosky` and pushed to `ghcr.io/eurosky-social/indigo`. Each build also pushes a git tag named after the image tag.

| Image     | Workflow                                                                             | Tags                                                                                                       |
| --------- | ------------------------------------------------------------------------------------ | ---------------------------------------------------------------------------------------------------------- |
| relay     | [container-relay-ghcr.yaml](.github/workflows/container-relay-ghcr.yaml)             | `relay-<sha>`, `relay-<YYYY-MM-DDTHH-mm-ssZ>`, `relay-latest`                                              |
| hepa      | [container-hepa-ghcr.yaml](.github/workflows/container-hepa-ghcr.yaml)               | `hepa-eurosky-<sha>`, `hepa-eurosky-<YYYY-MM-DDTHH-mm-ssZ>`, `hepa-eurosky-latest`                         |
| mock-csam | [container-mock-csam-ghcr.yaml](.github/workflows/container-mock-csam-ghcr.yaml)     | `mock-csam-eurosky-<sha>`, `mock-csam-eurosky-<YYYY-MM-DDTHH-mm-ssZ>`, `mock-csam-eurosky-latest`          |

### Relay releases

[release-relay.yaml](.github/workflows/release-relay.yaml) publishes the relay as a GitHub release when a `relay-v<version>` tag is pushed: one tarball, `relay-<version>-linux-amd64.tar.gz`, holding the `relay` binary and the admin dashboard (`public/`), with a `.sha256` next to it. Our hosts download it instead of building on the box.

```bash
git fetch origin
git tag relay-v0.1.0 origin/eurosky
git push origin relay-v0.1.0
```

The tagged commit must be on `eurosky`. We number the releases ourselves, since the relay has no upstream version. The `relay-<datetime>` tags belong to the container workflow and do not trigger a release.

### Palomar releases

[release-palomar.yaml](.github/workflows/release-palomar.yaml) publishes palomar the same way on a `palomar-v<version>` tag: `palomar-<version>-linux-amd64.tar.gz` (the `palomar` binary) with a `.sha256` next to it. It builds in a `golang:*-bookworm` container, not on the runner, because palomar links glibc through cgo and the appview host runs Debian 12 (glibc 2.36); the workflow fails if the binary needs a newer glibc.

```bash
git fetch origin
git tag palomar-v0.1.0 origin/eurosky
git push origin palomar-v0.1.0
```

As for the relay, the tagged commit must be on `eurosky` and we number the releases ourselves (upstream removed palomar).

Upstream's other `container-*` workflows are guarded with `if: github.repository == 'bluesky-social/indigo'` and never run here. Neither does `sync-internal.yaml`.

## Syncing with upstream

Every Monday the sync workflow fast-forwards `main`, merges it into a `sync/upstream-<date>` branch cut from `eurosky`, and opens a PR. You can also run it by hand from the Actions tab.

If the merge conflicts, the workflow fails and lists the files. Resolve it locally:

```bash
git fetch upstream origin
git switch -c sync/upstream-$(date +%F) origin/eurosky
git merge upstream/main
# resolve, then: go build ./... && make test && make lint
git push -u origin HEAD   # open a PR into eurosky, merge with a merge commit
```

`go.mod` / `go.sum` conflicts: take upstream's version (`git checkout --theirs go.mod go.sum`) and run `go mod tidy`, which re-adds the one dependency our code needs (`goimagehash`). If upstream regenerated code (`make lexgen`, `make cborgen`), rerun the generator after resolving instead of merging generated files by hand.

Turn on `git config rerere.enabled true` so git reuses your previous conflict resolutions.

## When upstream covers one of our changes

Revert ours on the sync branch **before** merging upstream, and name what replaced it:

```bash
git switch -c sync/upstream-$(date +%F) origin/eurosky
git revert <commit>   # "Drop <change>: superseded by bluesky-social/indigo#NNNN"
git merge upstream/main
```

Then update the table below. If upstream took our change as-is (we sent it upstream), the merge absorbs it and there's nothing to do.

To see what still differs from upstream:

```bash
git diff --stat main...eurosky                                              # what's different
git log --oneline --no-merges --right-only --cherry-mark main...eurosky     # = already upstream, + ours only
git log --first-parent --oneline eurosky                                    # our PRs and syncs only
```

## Our changes

| Change                                                                                                                                                  | Commit      | Files                                                                                                                                                      | Status                       |
| ------------------------------------------------------------------------------------------------------------------------------------------------------- | ----------- | ---------------------------------------------------------------------------------------------------------------------------------------------------------- | ---------------------------- |
| Relay: `--allow-private-networks` (`RELAY_ALLOW_PRIVATE_NETWORKS`) lets admin `requestCrawl` and the slurper reach private-network hosts (no SSRF guard) | `36ed2535`  | `cmd/relay/{handlers,main,service}.go`, `cmd/relay/relay/{host_checker,relay,slurper}.go`                                                                  | Ours only                    |
| Relay: `lexicon_type_counter` metric (commit ops per PDS and collection)                                                                                | `b7a3fc4c`  | `cmd/relay/relay/{ingest,metrics}.go`                                                                                                                      | Ours only; could go upstream |
| Relay: `host-throttled` accounts are no longer stranded on a host with room for them: re-evaluated on host move, upstream reactivation and dropped events; `changeLimits` promotes up to the free room and can be re-run; separate `host-throttled` label on `events_warn_counter` (EUR-280, EUR-344) | see git log | `cmd/relay/relay/{account,host,ingest,throttle_test}.go` | Ours only; to go upstream |
| Relay: cursor playback follows the disk log to its end before a consumer is crossed over to the live stream. Upstream gives up after 10 passes and takes the end of a full (or restart-resumed) log file for the end of the log, so a consumer reading no faster than the relay writes was switched to live past every event in between | see git log | `cmd/relay/stream/persist/diskpersist/{diskpersist,playback_test}.go`, `cmd/relay/stream/eventmgr/{event_manager,event_manager_test}.go` | Ours only; to go upstream |
| Rainbow: levers to keep live delivery ahead of consumers replaying from a cursor (EUR-429). `--persist-no-sync` drops the fsync per event that capped intake at the disk's fsync rate; cursor playback forwards stored bytes without decoding them and follows the log to its end before crossover; `--playback-rate-limit`, `--playback-global-rate-limit` and `--playback-exempt` pace playback only, never live delivery; `spl_playback_events_sent_total` and `spl_active_playbacks` metrics | see git log | `cmd/rainbow/{main.go,README.md}`, `splitter/{playback,playback_test,splitter,firehose,metrics}.go`, `events/events.go`, `events/pebblepersist/{pebblepersist,playback_test}.go` | Ours only; could go upstream |
| Flashes lexicon types (`api/flashes`, `cmd/lexgen/flashes.json`, `make lexgen`) and hepa `--collection-filter` (`HEPA_COLLECTION_FILTER`)                | `a5febc27`  | `api/flashes/*`, `cmd/lexgen/flashes.json`, `gen/main.go`, `Makefile`, `automod/consumer/firehose.go`, `cmd/hepa/main.go`                                  | Ours only                    |
| hepa: CSAM detection via an external service (`HEPA_CSAM_HOST`, `HEPA_CSAM_API_TOKEN`), `mock-csam` stand-in service and image, docker-compose            | `eb635a04`  | `automod/visual/{csam_client,csam_rule,metrics}.go`, `cmd/hepa/{main,server}.go`, `cmd/hepa/mock-csam/*`, `cmd/hepa/docker-compose.yml`                    | Ours only                    |
| hepa: 60s HTTP timeout for the Ozone client (serverless cold starts)                                                                                    | `6b431bcd`  | `cmd/hepa/server.go`                                                                                                                                       | Ours only                    |
| Docker: hepa and relay images cache Go modules and build without `.git`                                                                                 | `dc9fa5e4`  | `cmd/hepa/Dockerfile`, `cmd/relay/Dockerfile`                                                                                                              | Ours only                    |
| hepa: spam image detection by perceptual hash (`HEPA_SPAM_IMAGE_PATH`, `HEPA_SPAM_HASH_THRESHOLD`), reference image shipped in the hepa image             | `f0e4ed76`  | `automod/visual/{spam_hash_client,spam_hash_rule,metrics}.go`, `cmd/hepa/{main,server}.go`, `cmd/hepa/{Dockerfile,spam.jpg}`, `go.mod`, `go.sum`            | Ours only; demo              |
| Fork CI: upstream sync workflow, multi-arch GHCR image builds from `eurosky` for relay, hepa and mock-csam, golang.yml on `eurosky`                      | `275a927c`  | `sync-upstream.yaml`, `container-{hepa,relay,mock-csam}-ghcr.yaml`, `golang.yml`                                                                           | Ours only                    |
| Fork CI: relay releases (binary plus admin dashboard tarball) on `relay-v*` tags | see git log | `release-relay.yaml` | Ours only |
| Palomar (search service): upstream removed it in `bfc833d4` (2026-06-04); restored for our appview. No `container-palomar-*` workflows (eurosky-infra builds it on the host). Re-adds `purell`, `opensearch-go/v2`, `otelecho` to `go.mod` | see git log | `cmd/palomar/*`, `search/*`, `go.mod`, `go.sum`, `Makefile`, `README.md`, `HACKING.md` | Ours only; removed upstream |
| Palomar: actor search ranking from [blacksky-algorithms/indigo](https://github.com/blacksky-algorithms/indigo) `blacksky/customizations` (`b9a88d45`..`aded6011`): `function_score` on `followersFuzzy`, `pagerank`, `verified`, `has_custom_domain`; viewer follows from the appview DB (`APPVIEW_DATABASE_URL`, adds `lib/pq`) boosted 10x | see git log | `cmd/palomar/main.go`, `search/{handlers,query,server}.go`, `go.mod`, `go.sum` | Blacksky's; cherry-picked |
| Palomar: no indexer crash-loop on posts with a `reply` lacking `root` or a partial embed (Blacksky `68160b85`) | see git log | `search/{indexing,transform,transform_test}.go` | Blacksky's; cherry-picked |
| Palomar: profiles written as partial updates so external ranking signals (`followersFuzzy` from `palomar-sync`) survive a reindex (Blacksky `ab525e4a`) | see git log | `search/{indexing,transform,profile_update_test}.go` | Blacksky's; cherry-picked |
| Fork CI: palomar releases (binary tarball, built on Debian 12) on `palomar-v*` tags | see git log | `release-palomar.yaml` | Ours only |
| Palomar: identity events no longer hold up the firehose reader. The reader only queues the account (each account once, up to 50,000, dropping when full), and 8 workers of their own refresh its handle with one lookup instead of two. A handle update for a profile that was never indexed (`document_missing_exception`) is no longer an error. Metrics `search_identity_events{result}`, `search_identity_queue_length`, `search_identity_updates_failed` | see git log | `search/{identity,identity_update_test,firehose,indexing,metrics}.go` | Ours only |
| This file                                                                                                                                               | see git log | `EUROSKY.md`                                                                                                                                               | Ours only                    |

### Not carried over from the archive

Changes on `archive/eurosky-2026-09-23` that were left behind when the branch was rebuilt:

- **Relay warning counter for non-active accounts** (`1ee5fcb5b`): upstream took it as-is (`f54de4ed`).
- **hepa test harness** (`testing/hepa_*`, `testing/utils.go` story helper, `testing/*.jpg`, edits to `pds/` and `plc/fakedid.go`): upstream removed the `pds/` and `plc/` packages it relied on.
- **`automod/engine/engine.go`**: identity and account event processing commented out. A workaround, not a feature; upstream's code is kept.
- **`automod/cachestore` moved to `automod/consumer/cachestore`**: no functional change.
- **Downgrades** of `versioninfo` and `urfave/cli` (kw-cli) and the `replace github.com/bluesky-social/indigo => ./` in `go.mod`: rebase leftovers.
- **`api/bsky/unspeccedcheckHandleAvailability.go`**: stray generated file, unused.
- Whitespace-only edits to `README.md` and `automod/rules/blobs.go`.

## Palomar

Upstream removed Palomar (`cmd/palomar`, `search/`) on 2026-06-04; our appview still runs it, so this fork carries it. Upstream no longer touches those paths, so syncs don't conflict there, but they can break the build when upstream changes an API Palomar uses (`golang.yml` catches that on the sync PR: fix it on the sync branch). The Blacksky commits keep their author and carry `(cherry picked from commit …)`; to pick up more of their work, compare against `blacksky/customizations`:

```bash
git remote add blacksky https://github.com/blacksky-algorithms/indigo.git
git fetch blacksky
git log --oneline --no-merges eurosky..blacksky/blacksky/customizations -- search cmd/palomar
```
