---
description: "Every s3-orchestrator subcommand: serving, interactive config generation, validation, admin control, importing existing data, the terminal UI, and version reporting."
title: "CLI and TUI"
linkTitle: "CLI and TUI"
---


### init

Generates a configuration file interactively, prompting for the database, a backend with its quota and usage limits, and the virtual buckets with their credentials:

```bash
s3-orchestrator init
```

### version

Prints the binary version, Go version, and platform:

```bash
s3-orchestrator version
# s3-orchestrator v0.41.7 go1.26.0 linux/amd64
```

### validate

Validates a configuration file without starting the server. Exits 0 on success with a brief summary, or exits 1 with error details. Useful for CI pipelines or pre-deploy checks:

```bash
s3-orchestrator validate -config config.yaml
```

### admin

Operational CLI for inspecting and controlling a running instance. Requests are signed, so a keypair is required; it comes from the flags or the environment and never from the server's config file. The address resolves with the precedence **flag &rarr; environment &rarr; config file**, and `config.yaml` is loaded only when it is still missing. This lets a local binary target a remote instance with three environment variables and no server config:

```bash
export S3O_ADMIN_ADDR="https://s3.example.com"
export S3O_ACCESS_KEY_ID="$(your-secret-tool get access-key)"
export S3O_SECRET_ACCESS_KEY="$(your-secret-tool get secret-key)"
s3-orchestrator admin usage-reconcile
```

```bash
s3-orchestrator admin [flags] <command>
```

**Flags:**

| Flag | Default | Description |
|------|---------|-------------|
| `-config` | `config.yaml` | Path to config file; loaded only when `-addr` and its env var are unset |
| `-addr` | `$S3O_ADMIN_ADDR`, else config `server.listen_addr` | Server address |
| `-access-key` | `$S3O_ACCESS_KEY_ID` | Access key ID to sign requests with |
| `-secret-key` | `$S3O_SECRET_ACCESS_KEY` | Secret access key to sign requests with |
| `-json` | off | Emit raw JSON instead of human-readable text |

**Output format:**

Commands render human-readable text by default. Pass `-json` for the raw JSON
the server returns, suitable for scripting (`jq`, etc.):

```bash
s3-orchestrator admin status            # human-readable summary
s3-orchestrator admin -json status      # raw JSON for scripts
```

> **Migration note:** the default output is human-readable text. Earlier
> versions printed JSON unconditionally; scripts that parse stdout must add
> `-json` to keep the JSON contract.

**Streaming progress:**

The long-running commands stream per-item progress as they work rather than
blocking on a single final payload. In text mode each item renders on one line,
dotted out to its status and per-item duration; a final line summarizes the run.
`-json` mode emits one JSON object per line (NDJSON): a `start` event, a
`step_start`/`step_end` pair (or a single `step_end` for ops that settle items
concurrently or in batches) per item, and a terminal `result`.

| Command | Per-item verb | Item |
|---------|---------------|------|
| `rebalance` | `moving` | object key and the backends it moves between |
| `backfill-checksums` | `hashing` | object key |
| `scrub` | `verifying` | object key |
| `reconcile` | `reconciling` | backend |
| `replicate` | `replicating` | object key |
| `over-replication --execute` | `removing` | object key |
| `unreadable --execute` | `purging` | object key |
| `lifecycle` | `expiring` | object key |
| `remove-backend --purge --confirm` | `deleting` | object key |
| `object-delete -prefix -confirm` | `deleting` | object key |
| `compress-existing` / `decompress-existing` | `compressing` / `decompressing` | object key |
| `encrypt-existing` / `decrypt-existing` | `encrypting` / `decrypting` | object key |
| `rotate-encryption-key` | `rotating` | object key |

```text
$ s3-orchestrator admin backfill-checksums
backfill-checksums started
  hashing photos/a.jpg ............................. OK     (12ms)
  hashing photos/b.jpg ............................. OK     (9ms)
done: processed 2 (1.5s)
```

`replicate` and `over-replication` fan their work out across a worker pool, so
each item prints as one complete line when it finishes (no live dots) to keep
concurrent output from interleaving.

**Example output:**

`reconcile` dots each backend out to its result and prints a summary line. Run
it twice in a row and the second pass should converge toward a no-op:

```text
$ s3-orchestrator admin reconcile
reconcile started
  reconciling aws-east ........................... OK     (335ms)
  reconciling backblaze .......................... OK     (510ms)
  reconciling wasabi ............................. OK     (162ms)
  reconciling minio .............................. OK     (261ms)
done: imported 32, removed 4 across 4 backend(s) (1.3s)
```

Scope it to a single backend with `-backend`:

```text
$ s3-orchestrator admin reconcile -backend backblaze
reconcile started
  reconciling backblaze .......................... OK     (510ms)
done: imported 0, removed 0 across 1 backend(s) (0.5s)
```

`replicate` reports how many missing replicas it created:

```text
$ s3-orchestrator admin replicate
replicate started
done: created 0 copies (12ms)
```

`usage-reconcile` lists the per-backend byte adjustments it applied to
`bytes_used`, or an empty list when the ledger already matches:

```text
$ s3-orchestrator admin usage-reconcile
adjustments:
  aws-east: -3923096188
  backblaze: -612311667
  wasabi: -452341834
status: reconciled

$ s3-orchestrator admin usage-reconcile   # already consistent
adjustments:
status: reconciled
```

**Commands:**

```bash
# Show backend health (healthy, degraded or down), the calls an open circuit
# breaker is refusing, state flags (cordoned, draining, drained, drain-failed)
# and usage, then each backend's usage this period in every dimension (egress,
# ingress, request budgets or total requests) against its limit, if it has one,
# then the limit nearest full across the fleet, DB health and the instance
# that answered
s3-orchestrator admin status

# List all copies of an object across backends
# (s3-orchestrator tui browses the same data interactively)
s3-orchestrator admin object-locations -key "my-bucket/path/to/file.txt"

# Read, replace, or clear an object's tag set
s3-orchestrator admin object-tags -key "my-bucket/path/to/file.txt"

# Delete one object and every copy of it
s3-orchestrator admin object-delete -key "my-bucket/path/to/file.txt"

# Count what a prefix delete would remove, then run it
s3-orchestrator admin object-delete -prefix "my-bucket/path/"
s3-orchestrator admin object-delete -prefix "my-bucket/path/" -confirm

# Show cleanup queue depth and pending items
s3-orchestrator admin cleanup-queue

# Force flush usage counters to the database
s3-orchestrator admin usage-flush

# Drop every entry from the in-memory object data cache, on every instance
# when Redis is configured (returns 503 when caching is disabled in config)
s3-orchestrator admin cache-flush

# Inspect cache size and entry count
s3-orchestrator admin cache-stats

# Drop every cached copy of one key
s3-orchestrator admin cache-invalidate -key bucket/path/object.txt

# Drop every cached key under a prefix
s3-orchestrator admin cache-invalidate-prefix -prefix bucket/path/

# Trigger one replication cycle (creates missing replicas)
s3-orchestrator admin replicate

# Rebuild the replication queue from the object ledger, and report how many
# keys it found off the factor
s3-orchestrator admin replication-rebuild

# Trigger one rebalance cycle (redistribute objects across backends per the
# configured strategy; falls back to "spread" with defaults when unconfigured)
s3-orchestrator admin rebalance

# Run one lifecycle expiration sweep now, instead of waiting for the hourly
# tick. Streams a line per expired object, then the deleted and failed counts,
# so a rule that matches nothing is distinguishable from one that ran and
# found nothing expired.
s3-orchestrator admin lifecycle

# List copies encrypted with no key, and how many there are
s3-orchestrator admin unreadable -limit 50

# Delete every copy encrypted with no key: bytes, rows and quota
s3-orchestrator admin unreadable --execute

# Show count of over-replicated objects
s3-orchestrator admin over-replication

# Clean over-replicated objects (remove excess copies)
s3-orchestrator admin over-replication --execute

# Clean with a custom batch size
s3-orchestrator admin over-replication --execute --batch-size 200

# View the current log level
s3-orchestrator admin log-level

# Change log level at runtime (no restart or SIGHUP needed)
s3-orchestrator admin log-level -set debug

# Start draining a backend (migrates all objects to other backends);
# also restarts a drain that failed
s3-orchestrator admin drain <backend-name>

# Check drain state (draining, drained, or failed) and progress
s3-orchestrator admin drain-status <backend-name>

# Clear a drain, whatever its state, and return the backend to service unless
# it is cordoned (objects already moved are not moved back)
s3-orchestrator admin drain-cancel <backend-name>

# Stop new copies landing on a backend without moving anything; it keeps
# serving reads, and deletes and cleanup still reach it
s3-orchestrator admin cordon <backend-name>

# Let new copies land on a cordoned backend again (a drain in progress carries on)
s3-orchestrator admin uncordon <backend-name>

# Remove a backend's database records (S3 objects preserved, reversible via sync)
s3-orchestrator admin remove-backend <backend-name>

# Preview what --purge would destroy (dry-run)
s3-orchestrator admin remove-backend <backend-name> --purge

# Remove a backend AND delete its S3 objects (requires --confirm)
s3-orchestrator admin remove-backend <backend-name> --purge --confirm

# Encrypt all unencrypted objects, each copy rewritten to a new path on its
# own backend (requires encryption enabled)
s3-orchestrator admin encrypt-existing

# Decrypt all encrypted objects back to plaintext (requires encryption enabled for key access)
s3-orchestrator admin decrypt-existing

# Re-wrap every DEK not under the current key (key rotation)
s3-orchestrator admin rotate-encryption-key --all-stale

# Re-wrap only the DEKs under one key ID
s3-orchestrator admin rotate-encryption-key --old-key-id k-1a2b3c4d5e6f7a8b

# Store every uncompressed object as chunked zstd (requires a compression codec)
s3-orchestrator admin compress-existing

# Convert part of a fleet and stop; run it again to continue where it left off
s3-orchestrator admin compress-existing -max=1000

# Convert only one backend's copies, to bound the blast radius or pace the run
# against a single provider's read cost
s3-orchestrator admin compress-existing -backend wasabi-eu

# Rewrite every compressed object without its encoding; an encrypted copy
# stays encrypted
s3-orchestrator admin decompress-existing

# Trigger an on-demand integrity scrub cycle (verify stored hashes)
s3-orchestrator admin scrub

# Scrub with a custom batch size
s3-orchestrator admin scrub -batch-size 500

# Verify every copy of one object now, without waiting for its turn in the queue
s3-orchestrator admin scrub -key photos/2024/beach.jpg

# Scrub only one backend's copies
s3-orchestrator admin scrub -backend wasabi-eu

# List copies with no content hash and how many there are. -managed=true keeps
# the copies backfill hashes, -managed=false the unmanaged ones it leaves alone
s3-orchestrator admin unhashed -backend wasabi-eu -managed=true -limit 50

# Compute and store content hashes for all managed unhashed objects. A copy that can
# never be decoded (its row and bytes disagree about encryption, it is
# compressed with no codec configured, or it is encrypted with no encryptor
# configured) is skipped and counted as unreadable.
s3-orchestrator admin backfill-checksums

# Hash only the copies on one backend, which is what a restored backend needs
s3-orchestrator admin backfill-checksums -backend wasabi-eu

# Backfill with a custom batch size (objects fetched per pass)
s3-orchestrator admin backfill-checksums -batch-size 50

# Bound a single run and pace it so it fits the client timeout and
# doesn't hammer backends: process at most 500 objects, pausing 250ms
# between batches. The response reports "done" once the backlog drains;
# re-run until done.
s3-orchestrator admin backfill-checksums -max 500 -delay-ms 250

# Reconcile all backends (import untracked objects, remove stale DB entries)
s3-orchestrator admin reconcile

# Reconcile a single backend
s3-orchestrator admin reconcile -backend backblaze

# Show background worker last-tick health: for each worker, the latest tick on
# any running instance and the instance that ran it
s3-orchestrator admin workers

# Show every running instance: its id, mode, version, log level, last config
# reload and its own worker health
s3-orchestrator admin instances

# Make unclaimed cleanups due on the next worker pass. Omit -backend for all
# backends. The count reports rows updated. Attempts and DLQ entries are unchanged.
s3-orchestrator admin cleanup-queue retry [-backend NAME]

# List dead-lettered cleanup rows, or one backend's; requeue retries them
s3-orchestrator admin cleanup-dlq list [-backend NAME]
s3-orchestrator admin cleanup-dlq requeue [-backend NAME]

# Show the outcome of the last SIGHUP config reload
s3-orchestrator admin reload-status

# Show the running configuration as YAML, with secrets redacted, the log level
# in effect, and any file changes that wait on a restart
s3-orchestrator admin config

# Download the flight-recorder trace ring buffer to a file for `go tool trace`
# (requires debug.flight_recorder.enabled; -o sets the output path)
s3-orchestrator admin trace-snapshot -o trace.bin

# Declare virtual buckets and the credentials that reach them without editing
# the config file. Each of these takes a verb; run one without a verb to list
# what it accepts.
s3-orchestrator admin bucket list
s3-orchestrator admin user create -name nightly-backup
s3-orchestrator admin credential issue -user user-abc123
s3-orchestrator admin grant add -user user-abc123 -name backups
```

Requests are authenticated by a keypair, SigV4-signed, which is the same credential the S3 API takes. Pass `-access-key` and `-secret-key`, or set `$S3O_ACCESS_KEY_ID` and `$S3O_SECRET_ACCESS_KEY`; declare the administering keypair under `auth.root` in the configuration file.

What a keypair reaches is decided by the grants its user holds, so a narrower credential runs the subcommands it was granted and is refused the rest with `403`.

#### object-tags

`object-tags` has three modes, selected by which flags are present. With `-key` alone it reads the object's tag set; with `-tag` it replaces the set; with `-clear` it removes every tag:

```bash
s3-orchestrator admin object-tags -key photos/report.pdf
s3-orchestrator admin object-tags -key photos/report.pdf -tag team=infra -tag retain=30d
s3-orchestrator admin object-tags -key photos/report.pdf -clear
```

Tags are given as repeatable `key=value` pairs rather than a JSON document, so a set can be written from a shell without quoting one. Only the first `=` splits, so a value may itself contain one: `-tag expr=a=b` is the key `expr` with the value `a=b`.

`-tag` replaces the whole set, matching `PutObjectTagging`, so adding one tag to an object that has three means passing all four. `-clear` and `-tag` are refused together: they describe different outcomes for the same call. See [Object Tagging](tagging.md) for the limits and the storage model.

#### bucket, user, credential and grant

These four commands provision what the config file otherwise declares, storing it in the database instead. Each takes a verb after the command word:

| Command | Verbs |
|---|---|
| `bucket` | `list`, `create -name <name> [-max-multipart N]`, `delete -name <name>` |
| `user` | `list`, `create -name <name>`, `rename -id <id> -name <name>`, `delete -id <id>` |
| `credential` | `list`, `issue -user <id> [-label <text>] [-access-key <id> -secret-key <secret>]`, `revoke -access-key <id>` |
| `grant` | `add -user <id> [-kind <kind>] -name <name> [-permissions <list>]`, `set -user <id> [-kind <kind>] -name <name> [-permissions <list>]`, `remove -user <id> [-kind <kind>] -name <name>` |

Onboarding a client is three calls. The user comes first, because a keypair belongs to an identity rather than to a bucket:

```bash
s3-orchestrator admin user create -name nightly-backup
s3-orchestrator admin credential issue -user user-abc123 -label "backup job"
s3-orchestrator admin grant add -user user-abc123 -name backups -permissions list,read,write
```

##### What a grant names

`-kind` is one of `bucket` (the default), `backend`, or `orchestrator`. A **bucket** is the namespace clients address; a **backend** is one storage provider holding copies of those objects; the **orchestrator** is the service running in front of both, and is what a grant names for an operation belonging to no single bucket or provider - reading logs, rotating keys, provisioning.

`-name` is the one resource of that kind, or `*` for every one of them including those added later; the orchestrator takes no name, because a deployment has only one. `-bucket` remains an alias for `-name` on a bucket grant.

`instance` is still accepted as a spelling of `orchestrator`, and grants stored under it still authorize, but it renders as `orchestrator` in every listing. It was renamed because it read as one process of a deployment running several, when the grant has always covered every process.

`-permissions` is a comma-separated list, defaulting to `all`. A bucket grant takes `list-buckets`, `list`, `read`, `write`, `delete` and `tags`, or `all` for every one. `read` covers an object's tags as well as its bytes; `tags` is the right to change them. A backend or instance grant takes the `admin-` permissions -- `admin-read`, `admin-logs`, `admin-maintain`, `admin-convert`, `admin-keys`, `admin-cache`, `admin-cordon`, `admin-drain`, `admin-decommission`, `admin-config` and `admin-provision` -- or `admin-all`. Mixing the two in one grant is refused: a bucket cannot be drained, and the instance holds no objects.

```bash
# A monitoring credential that reads status and nothing else
s3-orchestrator admin grant add -user user-mon -kind orchestrator -permissions admin-read

# An operator who may drain and decommission any backend, present or future
s3-orchestrator admin grant add -user user-ops -kind backend -name '*' -permissions admin-drain,admin-decommission

# Broad read access that reaches buckets created later, narrowed on one
s3-orchestrator admin grant add -user user-ci -name '*' -permissions list-buckets,list,read
s3-orchestrator admin grant add -user user-ci -name secrets -permissions list-buckets
```

A named grant replaces the wildcard for the bucket it names rather than adding to it, which is what lets broad access be carved down on one bucket. A bucket wildcard is expanded against the buckets a deployment declares when the registry is published, so creating a bucket extends it.

##### add versus set

`add` is the imperative form: give this user access to this resource. `set` is the declarative one: this user's access here is exactly these permissions, whether or not a grant already exists.

```bash
# Narrow an existing grant without a window where the client reaches nothing.
s3-orchestrator admin grant set -user user-abc123 -name backups -permissions list,read
```

`set` upserts, so re-running it converges rather than failing the second time, and changing a permission set replaces it in place rather than revoking and re-granting. That is what a caller driving this from a config file or a Terraform run wants; `add` stays the one to reach for at a terminal.

##### Renaming an identity

`user rename` changes the name an identity is read by and leaves its ID alone, so the credentials and grants hanging off it are untouched:

```bash
s3-orchestrator admin user rename -id user-abc123 -name nightly-backup-v2
```

There is no other way to correct a name: `user delete` is refused while the user holds a credential or a grant, so destroy-and-recreate cannot get there.

`credential issue` prints the secret once, on stdout and nowhere else, so it can be captured into a secret store without passing through a log line. Nothing reads it back afterwards: a caller that loses it issues a replacement and revokes the old one. Several keypairs may name one user, which is what lets one be rotated while the rest keep working.

##### Registering a keypair you already hold

`-access-key` and `-secret-key` record a keypair instead of minting one, for a caller whose secrets are generated somewhere else - Terraform, a secret manager, a config-management run:

```bash
s3-orchestrator admin credential issue -user user-abc123 -label "vault-managed" \
  -access-key "$ACCESS_KEY" -secret-key "$SECRET_KEY"
```

Both are required together; one alone is refused rather than half-minted. The response echoes what was recorded, so the same command shape covers both paths.

This is what makes the call safe to re-run. A caller rebuilding lost state re-registers the keypair it holds rather than minting a second one it then has to distribute. An access key another credential already claims - from either source - is refused with `409` rather than overwriting it.

Every listing carries a source column. An entry marked `config` comes from the config file, and the server refuses to change it - those are edited in the file and applied with `SIGHUP`. See [config versus the provisioning API](configuration.md#config-versus-the-provisioning-api) for the precedence rule.

Removal is refused while something still depends on it. A bucket that holds objects or is granted to a user, and a user that holds credentials or grants, all fail with the reason, so emptying a bucket and revoking a credential stay deliberate acts.

Every change takes effect on the next request rather than the next restart: the registry the request path authenticates against is rebuilt before the command returns.

### tui

Full-screen terminal UI. Launches an interactive [Bubble Tea](https://github.com/charmbracelet/bubbletea) app with a persistent left navigation bar: **Dashboard**, where it opens, summarizes the fleet - the fleet's storage against its limits, the limit nearest full across every storage quota and usage limit with how long until it resets, the replication factor with how many virtual buckets set their own, the replication and verification backlogs, encryption and compression coverage, usage for the period, the cleanup queues and the session's newest action results, and below that a block per backend, opened by a rule naming it with its health, drain state and usage cycle, over its storage and its usage in each dimension (egress, ingress, and each request budget or its total requests), with a bar against each limit, marked red and full once used up, and `no limit` where there is none. The summary stays put while up and down scroll the backend blocks; **Files** browses the object namespace one prefix at a time and, on any object, opens an inspector pane showing every backend copy; **Backends** shows the configured backends and their live status, with the highlighted one's configuration and usage limits below the table; **Buckets** lists the virtual buckets both the config file and the store declare, marking which are read-only and which identities reach each one, with each bucket's stored form and replication factor, or the deployment's marked `(default)` where the bucket sets none; **Replication** shows a self-refreshing view of replication health; **Workers** shows each background service's last-tick health; **Cleanup** shows the cleanup queue and its dead-letter table; **Integrity** lists the unhashed and unreadable copies; **Cache** shows the object data cache's utilization and hit rate; **Config** shows the running configuration; **Logs** shows recent structured log entries; **Ops** runs admin write actions. The pane with keyboard focus is shown with a bright title bar (the other is muted). Resolves the address and the signing keypair the same way `admin` does:

```bash
export S3O_ADMIN_ADDR="https://s3.example.com"
export S3O_ACCESS_KEY_ID="$(your-secret-tool get access-key)"
export S3O_SECRET_ACCESS_KEY="$(your-secret-tool get secret-key)"
s3-orchestrator tui
```

![The TUI Dashboard, where it opens: the fleet summary above a block per backend](/docs/images/tui-dashboard.png)

![The TUI Files section browsing a prefix](/docs/images/tui-files.png)

**Flags:**

| Flag | Default | Description |
|------|---------|-------------|
| `-config` | `config.yaml` | Path to config file; loaded only when `-addr` and its env var are unset |
| `-addr` | `$S3O_ADMIN_ADDR`, else config `server.listen_addr` | Server address |
| `-access-key` | `$S3O_ACCESS_KEY_ID` | Access key ID to sign requests with |
| `-secret-key` | `$S3O_SECRET_ACCESS_KEY` | Secret access key to sign requests with |
| `-theme` | `$S3O_TUI_THEME`, else `dark` | Colour theme: a preset, then `slot:colour` overrides |

**Themes:** the theme spec follows fzf's `--color`: an optional preset, then comma-separated `slot:colour` overrides. The presets are `dark` (Tokyo Night, the default), `light` (Tokyo Night Day, for light terminals) and `high-contrast`. A colour is a hex value (`#rgb` or `#rrggbb`) or a 256-colour code from 0 to 255. An unknown preset, unknown slot or invalid colour stops the TUI at startup with an error naming it.

```bash
s3-orchestrator tui -theme light
export S3O_TUI_THEME="dark,accent:#ff9e64,ok:114"
```

| Slot | Colours |
|------|---------|
| `title-bg`, `title-fg` | The title bar of the focused pane, and the text of the confirmation prompt |
| `surface` | The title bar of the unfocused pane |
| `accent` | The active nav entry, the focused nav divider, and table headers |
| `header` | The logs column header and the inspector's tag label |
| `selected-bg`, `selected-fg` | The highlighted table row |
| `text` | Nav entries, tag values, and INFO log levels |
| `muted` | Paths, notices, and the unfocused title text |
| `border` | The nav divider while the content has focus |
| `ok`, `warn`, `error` | Healthy states, warnings and the confirmation prompt, and failures |

**Keys:**

| Key | Action |
|-----|--------|
| `tab` | Move focus between the sidebar and the content area |
| `g` | Jump to the Dashboard |
| `f` | Jump to the Files section |
| `b` | Jump to the Backends section |
| `v` | Jump to the Buckets section |
| `p` | Jump to the Replication section |
| `w` | Jump to the Workers section |
| `u` | Jump to the Cleanup section |
| `i` | Jump to the Integrity section |
| `c` | Jump to the Cache section |
| `n` | Jump to the Config section |
| `l` | Jump to the Logs section |
| `o` | Jump to the Ops section |
| `L` | Cycle the Logs level filter (all / INFO / WARN / ERROR) |
| `F` | In Logs, follow new entries as they arrive |
| `t` | In Cleanup, switch between the pending and dead-letter listings; in Integrity, between the unhashed and unreadable listings |
| `m` | In Integrity's unhashed listing, cycle all, managed and unmanaged copies |
| `R` | In Cleanup's dead-letter listing, requeue the selected row's backend; in Backends, reconcile the selected backend (asks to confirm) |
| `d` | In Backends, drain the selected backend (asks to confirm) |
| `C` | In Backends, cordon the selected backend, or uncordon it when it is already cordoned (asks to confirm) |
| `Q` | In Backends, requeue the selected backend's dead-lettered cleanups (asks to confirm) |
| `x` | In Backends, cancel the selected backend's drain, in any state (asks to confirm) |
| `D` | In Files, download the selected object to a prompted local path, or everything under the selected directory into a new local directory |
| `U` | In Files, upload a local file under a prompted key |
| `X` | In Files, delete the selected object, or everything under the selected directory (asks to confirm) |
| `R` | In Workers, run the Ops action that does the selected worker's job, as if chosen from the Ops menu |
| `S` | In the inspector, verify every copy of the object now (asks to confirm) |
| `t` | In the inspector, edit the object's tag set in a prompt pre-filled with the current one |
| `T` | In the inspector, clear the object's tag set (asks to confirm) |
| `y` / `n` | Accept / cancel a pending action confirmation |
| `up` / `down` | Move the selection (or the sidebar highlight when it has focus) |
| `enter` / `right` | Open: a sidebar section, a prefix, or the inspector on an object; in Backends, the selected backend's action menu |
| `backspace` / `left` / `h` | Go up one prefix; from the inspector or Backends, return to where you were |
| `/` | Filter the current listing by substring; in Logs, filter the entries by text in the component or message |
| `s` | In Files, cycle the sort order (name / size); in Backends, Buckets, Workers, Cleanup and Integrity, sort by the next column, then back to the server's order |
| `S` | Reverse the table's sort (in the inspector, `S` verifies the object instead) |
| `esc` | Clear the filter; from the inspector or Backends, step back |
| `r` | Refresh the current view now |
| `?` | Show every key the current pane answers; any key closes it |
| `q` / `ctrl+c` | Quit |

The footer lists only each pane's main keys; `?` shows the rest. The sorted column's header is marked `^` (ascending) or `v` (descending). An action's result appears in the footer until the next keypress, and every result from the session is also listed under **recent actions** at the bottom of the Dashboard.

The panes refresh on their own, so they stay current without a keypress. Backends and the sidebar's database health refresh every 10 seconds, Replication every 3, Cleanup every 10 and Buckets every 30, whichever pane is showing, so each is up to date the moment you open it. The Dashboard reads those same snapshots and makes no requests of its own. Workers and Cache refresh every 5 seconds, but only while their own pane is showing: behind a load balancer, their readings come from whichever instance answered. Integrity refreshes every 30 seconds, also only while it is showing. Logs and the Files listing refresh only when you press `r`, because you are reading and navigating them. A refresh keeps your selection on the same row.

The listing pages lazily: scrolling past the bottom of a truncated prefix pulls the next page. Press `/` to filter the loaded rows by substring, and `s` to sort by name or size. Objects show their stored size in human-readable units alongside child prefixes.

The inspector renders one row per backend copy - backend, size, age, whether the copy is encrypted, its key id, a content-hash prefix, and how long ago that hash was last checked against the stored bytes - sourced from `GET /admin/api/object-locations`. It is the interactive equivalent of `admin object-locations`, and like the rest of the admin surface it never displays raw key material.

Above the table, a `tags:` line shows the object's [tag set](tagging.md), or `(none)`. It sits outside the table because a tag set belongs to the object rather than to any one copy, so repeating it down every row would suggest the copies could differ. A failed tag read leaves the line empty rather than replacing the copy ledger with an error, since that ledger is what the pane is for.

Press `t` to edit the set. The prompt opens on the current set written the way the `x-amz-tagging` header writes it, `k1=v1&k2=v2`, with spaces as `+` and `&`, `=` or `%` inside a value percent-encoded, and submitting replaces the whole set. A repeated key or a value that does not decode is refused in the footer before anything is sent. The prompt will not submit an empty value, so `T` clears the set instead, after a confirmation.

A copy reading `never` under `VERIFIED` has a recorded hash that nothing has ever read back, which is not the same as a copy known to be intact. Press `S` to verify every copy of the object immediately rather than waiting for the scrub queue to reach it; the footer reports how many passed and names any that did not. A copy whose bytes do not match its hash is discarded and rebuilt from a healthy one, exactly as a scrub pass would, so the confirmation says so.

![The TUI inspector showing an object's backend copies](/docs/images/tui-file-details.png)

The **Backends** section is the interactive equivalent of `admin status`, sourced from `GET /admin/api/status`. It renders one row per configured backend - circuit-breaker health (`healthy`, `degraded` while some calls are refused, `down` while all are), state flags (cordoned, draining, drained, drain-failed), quota used and limit, a `USE%` column (used / limit), and object count. A stats line under the title shows the metadata database health (green when healthy, red when not) and the total usage across backends (`used / limit (pct%)`, coloured by fill). The pane polls every 10 seconds; press `r` to poll now. Every figure is read on each poll.

Below the table, the highlighted backend is shown in full, and the detail follows the cursor as it moves: its health with the refused calls by name, its flags, its endpoint, region, bucket and `max_object_size`, what it holds (objects, copies backfill has yet to hash, uploads in progress, and what compression saves), the optional features it has refused when there are any, and its storage and each usage dimension counted over its own usage cycle, with a bar against each limit and `no limit` where there is none. A request budget's bar names the calls it charges; once the budget is used up those names turn red, because the backend refuses them until the cycle resets. The detail also names the instance that answered (id, version, mode and uptime), since circuit-breaker state and refused features are that instance's own view and can differ between instances behind a load balancer.

Four admin actions act on the highlighted row, each behind a confirmation naming that backend so a keystroke on the wrong row cannot start work on it: `d` drains every copy off it, `C` cordons it so no new copies land on it (or uncordons it when it is already cordoned), `R` reconciles metadata against its storage, and `Q` requeues its dead-lettered cleanups. `a` (or `enter`) opens the backend's own action menu: scrub, backfill checksums, reconcile, requeue dead-lettered cleanups, retry queued cleanups, and the encrypt, decrypt, compress and decompress passes scoped to that backend. Backend removal is deliberately not here - it is irreversible with `purge=true` and stays an `admin remove-backend` operation, behind its two-phase confirmation.

A drain runs for as long as it takes, so the TUI follows it: once accepted, a line under the stats reports the objects moved and what remains, refreshed every couple of seconds until the drain finishes or is cancelled. It keeps following while you look at other panes, and the footer reports when the drain finishes or fails, wherever you are. Press `x` on a backend to cancel its drain, whether in progress, drained or failed and whoever started it, which returns the backend to service unless it is cordoned; copies already moved stay moved. The key is only offered on a backend with a drain.

The metadata database health is also shown persistently at the bottom of the sidebar (`db ok` green / `db DOWN` red), fetched at startup so it is visible from every section.

The **Replication** section shows cluster-wide replication health, sourced from `GET /admin/api/replication` - the deployment's replication factor, each virtual bucket setting a factor of its own, and the current under-replicated and over-replicated object counts, with the time they were read. Replication reads as disabled only when the deployment is at factor 1 and no virtual bucket sets its own. It refreshes every 3 seconds whichever pane is showing (the counts drift constantly as workers reconcile), so the view is live the moment you open it. The pending counts are coloured amber when there is a backlog and green at zero. Press `r` to force an immediate refresh. The endpoint counts the replication queue, so polling it is cheap and the counts are current.

The **Workers** section shows every registered background service's last-tick health, sourced from `GET /admin/api/workers` - last success, last failure, consecutive failure count, and the last error. A worker that is running but failing every tick looks identical to a healthy one in `/health`, so this is where that difference surfaces; the title bar reports how many services are currently failing. With Redis configured the list covers every running instance: each service shows the tick of whichever instance ran it last, so the answer does not depend on which instance the load balancer picked. Without Redis, an `api`-mode instance lists only the services it runs: the usage flush, fleet snapshot and circuit breaker watchdog.

The **Cleanup** section shows the cleanup queue and its dead-letter table, sourced from `GET /admin/api/cleanup-queue` and `GET /admin/api/cleanup-dlq`. Both listings share the pane, toggled with `t`, and the title bar carries both depths so a backlog in the listing you are not looking at stays visible. The depth is the true total; the listing itself is one page of it. On the dead-letter listing, `R` requeues every dead-lettered row for the selected row's backend (`POST /admin/api/cleanup-dlq/requeue`) - a whole-backend operation, which is what the confirmation names, and the pane reloads afterwards so the depths stay honest.

The **Integrity** section lists the copies the integrity passes act on, sourced from `GET /admin/api/unhashed` and `GET /admin/api/unreadable`: the copies with no content hash, and the copies encrypted with no key. Both listings share the pane, toggled with `t`, and the title bar carries both totals. `m` narrows the unhashed listing to the managed copies, which backfill hashes, or to the unmanaged ones, which it leaves alone; a page in key order can otherwise be all of one kind. The total is the true count under the filter; the listing itself is one page of it. The pane refreshes every 30 seconds, and only while it is showing, since each refresh reads a page of the ledger.

![The TUI Integrity section listing managed and unmanaged unhashed copies](/docs/images/tui-integrity.png)

The **Cache** section shows the object data cache, sourced from `GET /admin/api/cache` - entry count, bytes held against the configured maximum, and the lifetime hit rate. The hit rate is coloured for a cache doing its job rather than a full one: green at 60% and above, amber down to 25%, red below. A cache nothing has read yet says so instead of reporting 0%, which would read as a broken cache. When object caching is disabled the endpoint answers 503 and the pane reports that as configuration, not failure.

The **Config** section shows the configuration the server is running, sourced from `GET /admin/api/config`: the YAML a config file would hold, with defaults filled in and secrets shown as `(redacted)`. The title carries the log level in effect, which `PUT /admin/api/log-level` can change until the next restart. Fields edited in the file and reloaded with `SIGHUP` that only apply on a restart are listed above the YAML. Under them, sourced from `GET /admin/api/instances`, is the outcome of each instance's last reload: its status, generation and how long ago it finished, with the load error or each failed hook's error beneath. The instance id labels each line when more than one instance reports. If the instance reports cannot be read, a warning takes their place and the YAML still shows. Press `r` to refresh.

The **Logs** section shows recent structured log entries from the instance's in-memory log buffer, sourced from `GET /admin/api/logs` - the same buffer the web dashboard's logs pane reads. Each row is time, level, component, and a human-readable message with its structured attributes appended as `key=value` pairs (not raw JSON). The level is colour-coded by severity (WARN and ERROR stand out; INFO stays neutral). Press `L` to cycle the minimum-level filter (all / INFO / WARN / ERROR) and `r` to refresh. Press `F` to follow: the pane re-fetches every 2 seconds and stays on the newest entries unless you have scrolled up to read older ones; press `F` again to stop. Behind a load balancer each fetch may reach a different instance's buffer. Press `/` and type to narrow the loaded entries to those whose component or message, attributes included, contains the text; the title shows how many match, `enter` keeps the filter, and `esc` clears it.

Beyond browsing, the TUI can trigger a growing set of **admin actions**. Every write action shows a `y/N` confirmation before it runs, and its result (or error) is reported afterwards. Instance-wide actions live on the Ops menu; an action that targets one row, such as the Cleanup pane's requeue, lives on the pane that shows the row.

The **Files** section acts on objects as well as browsing them. `D` downloads the highlighted object to a prompted local path, `U` uploads a local file under a prompted key, and `X` removes the highlighted row. Both prompts start filled with a sensible answer - the object's base name, or the current prefix plus the file's name - so the usual case is a keystroke away and anything else is an edit.

`D` on a directory downloads everything under it into a new local directory, mirroring the key layout beneath the prefix; the footer counts objects and bytes as they arrive. The download is all or nothing: objects land in a temporary directory beside the destination, which is renamed into place only once every object is written, and any failure removes it. A destination that already exists is refused rather than merged into, and a key that cannot be a plain relative path (one containing `..`, for instance) fails the download before anything is fetched. Folder-marker keys ending in `/` hold no bytes and are skipped. One transfer runs at a time.

Deleting a directory removes everything under it, so the confirmation states how many objects that is rather than just naming the prefix: the pane counts a page of keys first and asks "Delete 128 objects under bucket/photos/?". A prefix with more objects than one page holds reads as "at least 1,000", since understating what a delete will remove is worse than being vague about the total. Once confirmed, the delete runs in the output pane like an Ops action, a line per object, so a prefix of any size runs to the end. `admin object-delete -prefix` previews the same count without `-confirm`.

Downloads and uploads move real bytes, so the status line reports the progress (`downloading bucket/db.sql   45.2 MiB / 120.0 MiB (37%)`) while the interface stays responsive. A download writes to a temporary file beside its destination and renames it into place only once the whole body has landed, so an interrupted transfer leaves nothing where a complete file would be - a failure reports what went wrong rather than leaving a truncated file to be discovered later.

The **Ops** section, reached with `o`, is the full menu, grouped by kind: the maintenance passes (rebalance, replicate under-replicated objects, clean over-replicated copies, rebuild the replication queue, scrub, backfill checksums, reconcile metadata, reconcile usage counters, flush usage counters to the database, expire objects by lifecycle rule, purge unreadable copies), cache control (flush the cache, invalidate one key, invalidate a prefix), the encryption transitions (encrypt existing, decrypt existing, rotate the encryption key), and the compression transitions (compress existing, decompress existing, each with a batch variant). Accepting the confirmation switches to a scrolling output pane immediately, so an operation that takes minutes reports that it started rather than leaving the menu live until it finishes.

An entry ending in `...` asks for a value first: the key or prefix to invalidate, or the key id to rotate away from. Type it and press `enter`, or `esc` to abandon the action. An empty value is refused in the prompt rather than sent, since the endpoints that take one reject an empty value on purpose. Rotation still confirms after the key id is entered; cache invalidation does not, because the value typed is itself the statement of intent and nothing is lost but a cached copy.

The long-running operations render the same live progress stream `admin` shows on the command line, one line per item - a rebalance names each object and the backends it travelled between. The rest finish in a single round trip and report what changed in the operation's own terms: `dropped 1,204 cache entries`, `corrected 2 backends: e2 -162.1 MiB, oci +4.1 MiB`, `encrypted 1,200 objects, 3 failed`. An operation that did not run - a rebalance already within threshold, a feature not configured - says so instead of reporting a false zero. Press `esc` to step back to the menu, then to the nav.

![The TUI Logs section at INFO and above, showing recent structured log entries](/docs/images/tui-logs.png)

![The TUI Backends section showing per-backend status](/docs/images/tui-backends.png)

## Importing Existing Data

The `sync` subcommand imports objects from an existing backend bucket into the orchestrator's metadata database, on demand, without waiting for the reconcile cycle to reach that backend.

Objects are recorded at the key the backend actually holds them under. An object already under a virtual bucket's prefix (`my-files/photos/cat.jpg`) is imported as a managed object and behaves like any other. An object outside every configured prefix (`cat.jpg` at the bucket root) is recorded as **unmanaged**: it counts toward the backend's quota, because the bytes are really there and placement decisions depend on accurate totals, but replication, rebalance, drain and integrity passes leave it alone. It is also not reachable through the S3 API, since no virtual bucket claims it.

Importing raw data at the bucket root therefore makes the orchestrator *aware* of it, not responsible for it. To bring such objects under management, move them under a virtual bucket's prefix on the backend first, then sync.

### Encrypted objects

Import reads the start of each object to see whether it is an orchestrator encryption envelope, because recording ciphertext as plaintext would make the read path serve raw encrypted bytes to clients.

An envelope needs the key that encrypted it. Every write mints its own key, so a matching object key is not enough to prove a stray copy belongs to the row the ledger still holds: import adopts an existing copy's key only when the object's header shows the two came from the same encryption. That is the normal case for a replica whose row was lost, and it is imported fully readable.

An envelope no surviving row can decrypt is recorded as encrypted with no key, and as unmanaged. It counts toward quota, but clients cannot list or read it and no worker acts on it, and it is counted under `s3o_import_classified_total{decision="unreadable"}`. Restore those objects from another source or delete them; the key is gone.

### Compressed objects

An object stored compressed is recognised by its seek table, not by the Zstandard frame magic. The stored form is a valid Zstandard stream by design, so the magic alone would equally match a `.zst` file uploaded as ordinary content, and decoding one of those on read would hand the client back something they never uploaded. A plain zstd encoder never writes a seek table, so its presence is what separates the two.

Recognised objects are imported with the logical size their seek table declares and counted under `s3o_import_classified_total{decision="compressed"}`. Anything not recognised is imported as the verbatim bytes it appears to be.

The frame magic is checked against the object header the import already reads, so only an object that could plausibly be an encoding pays the extra read of its tail. Importing a backend of ordinary objects costs exactly what it did before.

A compressed object that is also encrypted cannot be recognised this way, since compression runs first and its encoding is inside the ciphertext. Those are covered by the same key adoption described above, which carries the compression columns along with the key.


### Dry run first

Always preview what would be imported before committing:

```bash
s3-orchestrator sync \
  --config config.yaml \
  --backend oci \
  --bucket my-files \
  --dry-run
```

### Run the import

```bash
s3-orchestrator sync \
  --config config.yaml \
  --backend oci \
  --bucket my-files
```

`--bucket` records which virtual bucket the import was run for and appears in the log. It does not affect the keys written: those come from the backend listing verbatim, and whether an object is managed is decided by the prefixes of every configured bucket.

### Partial import with --prefix

Import only objects under a specific key prefix:

```bash
s3-orchestrator sync \
  --config config.yaml \
  --backend oci \
  --bucket my-files \
  --prefix "photos/"
```

Objects already tracked in the database for that backend are automatically skipped. The command logs per-page progress and a final summary.

### Sync flags

| Flag | Default | Description |
|------|---------|-------------|
| `--config` | `config.yaml` | Path to configuration file |
| `--backend` | (required) | Backend name to sync from |
| `--bucket` | `""` | Virtual bucket the import is being run for; recorded in the log, not used to build keys |
| `--prefix` | `""` | Only sync objects with this key prefix |
| `--dry-run` | `false` | Preview without writing to the database |

