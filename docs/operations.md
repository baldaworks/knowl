# Operations and configuration

<a id="service-operations"></a>

This is the shared configuration and operator reference for local and service use.

If you only need the product overview, start with [README.md](../README.md).
Start with the [local quickstart](local.md) or [service quickstart](service.md).
See [agent configuration](agents.md) for maintainers and the
[Codex plugin guide](local-codex.md) for consumer MCP integration.

## Runtime model

Knowl is a standalone knowledge service with:

- one or more isolated canonical scope workspaces;
- one ingest pipeline;
- rebuildable operational state and projections;
- MCP and HTTP transports over the same application services.

Use the CLI for a project-local workflow or run a persistent MCP/HTTP service.
Go applications can compose the same runtime in-process; see
[Go application integration](#go-application-integration).
For multi-scope configuration, selection, compatibility, backup and readiness,
see [Multiple knowledge scopes](multi-scope.md).

## Maintenance workers

`knowl.workers` defaults to `1`; set it to `2` to allow a second maintenance
operation to infer while the first waits for its model. Only integer `1` and `2`
are supported. Omitted means one; explicit zero, strings, fractions and larger
values fail preflight. This setting applies to serving and `knowl run` alike.

```yaml
knowl:
  workers: 2
```

Each worker owns an independent maintainer runtime. Its provider process is
reused across operations. Each operation gets a fresh session, shared only
with its own output corrections. Two workers can
double the configured provider tree's process count, memory and inference cost.
A provider tree can itself contain multiple processes. Concurrent operations
may finish in a different order; this setting makes no throughput guarantee.
Programmatic `Options.Maintainer` is a singleton and requires capacity one.
A supplied `RuntimeFactory` must build a fresh agent for each owner.

The asynchronous scheduler, synchronous Drain/RunOnce, explicit hierarchy and
optional model-lint calls share the same execution capacity. There is no live
resizing. Direct hierarchy and model-lint admission include waiting in a total
five-minute bound, shortened by the caller's deadline and existing read limits.
Concurrent Drain invocations wait cancelably; each reports only its own claims.
Wake hints are bounded and lossy; accepted operations remain in durable storage
and periodic scans recover missed hints. Work is claimed only after admission.

Inference runs outside the canonical write lock. A shared publication gate
orders commit, full-snapshot projection and durable outcome across source
maintenance, hierarchy and source synchronization. Catalog and log preconditions
can conflict even when operations edit different factual pages. A stale plan
fails permanently with class `canonical_conflict` and reason
`precondition_failed`, preserving the first commit. Knowl does not automatically
rebase, replan or spend an output-correction turn on this conflict. Review the
current workspace before an explicit retry.

Stop first closes admission and new claims, then allows active owners to drain
within the active shutdown caller's bound. When that bound expires, Stop cancels
active executions and returns the context error. A concurrent Stop waiting for
shutdown serialization honors its own deadline and returns its context error
without canceling the first caller's graceful drain. Stop retains resources still
in use; a subsequent Stop joins exited owners and retries failed cleanup before
closing the store.
Providers and custom maintainers must cooperate with context cancellation.
A provider or custom maintainer that ignores cancellation can delay final
cleanup; the host does not force-close its live resources. Startup recovery
precedes worker admission.
Stop all writers before standalone projection rebuilds, migrations or backups.

To roll back capacity, stop and drain the old host, set `workers: 1`, then
restart. Preserve the complete workspace, immutable raw revisions, operational
database and recovery journal. Interrupted operations use normal durable recovery.

## Configuration

The CLI loads `.config/knowl/config.yaml` by default. `--config-dir` selects an
additional config root and `--profile` selects a top-level profile.

The config has two sections:

- `runtime:` — shared provider registry in Balda-compatible typed shape
- `knowl:` — Knowl application settings

SQLite example:

```yaml
runtime:
  providers:
    opencode:
      type: opencode_acp
      opencode_acp:
        model: opencode/big-pickle

knowl:
  provider: opencode
  workers: 1
  output:
    max_corrections: 1
  workspace:
    path: .
  storage:
    type: sqlite
    sqlite:
      path: .knowl/knowl.sqlite
  scope: local
  server:
    listen_addr: 127.0.0.1:8080
  web:
    enabled: false
  operator:
    token: replace-with-a-local-secret
```

PostgreSQL example:

```yaml
knowl:
  storage:
    type: postgres
    postgres:
      dsn: ${KNOWL_POSTGRES_DSN}
```

Container baseline example:

```yaml
knowl:
  workspace:
    path: /var/lib/knowl/knowledge
  storage:
    type: sqlite
    sqlite:
      path: .knowl/knowl.sqlite
  server:
    listen_addr: 0.0.0.0:8080
```

Two-source example with optional automatic startup sync disabled:

```yaml
runtime:
  providers:
    opencode:
      type: opencode_acp
      opencode_acp:
        model: opencode/big-pickle

knowl:
  provider: opencode
  workspace:
    path: /var/lib/knowl/knowledge
  sources:
    - id: engineering
      priority: high # New jobs run before eligible normal jobs. Omitted defaults to normal.
      type: filesystem
      filesystem:
        root: /sources/engineering
        include: ["**/*.md"]
        flavor: obsidian
      sync:
        on_start: false
        interval: 5m
        retry_initial: 1s
        retry_maximum: 1m
        max_documents: 10000
    - id: operations
      type: filesystem
      filesystem:
        root: /sources/operations
        include: ["**/*.md"]
        flavor: markdown
      sync:
        on_start: false
        interval: 5m
        retry_initial: 1s
        retry_maximum: 1m
    - id: catalog
      type: filesystem
      filesystem:
        root: /sources/catalog
        include: ["**/*"]
        flavor: okf
      sync:
        on_start: false
        interval: 5m
    - id: handbook
      type: git
      git:
        remote: https://github.com/example/handbook.git
        ref: refs/heads/main
        ref_kind: branch
        include: ["docs/**/*.md"]
        exclude: ["**/index.md", "docs/private/**"]
        flavor: markdown
        uri_base: https://github.com/example/handbook/blob
        auth:
          secret_env: HANDBOOK_GIT_TOKEN
        max_transfer_bytes: 524288000
        max_cache_bytes: 536870912
      sync:
        on_start: false
        interval: 5m
```

Notes:

- `knowl.provider` selects one entry from `runtime.providers`. A runnable host
  fails before readiness when no configured or explicitly injected maintainer
  is available.
- `knowl.storage.type` selects one optional typed storage block.
- when storage is omitted, Knowl defaults to SQLite.
- default local listen address is `127.0.0.1:8080`; container deployments
  may override it with `0.0.0.0:8080` or another literal IP bind.
- API, MCP and Web authentication are configured independently. Empty
  `auth_mode` resolves to `token` when `knowl.operator.token` is nonempty and
  to `public` otherwise. Empty `access_mode` always resolves to `read_only`.
  Health and readiness probes remain unauthenticated. See
  [HTTP facade access control](access-control.md).

### Source inventory limits

`sources[].sync.max_documents` sets the complete-inventory limit independently
for each configured source. It defaults to `1000` when omitted and accepts
integers from `1` through `50000`, inclusive. Zero, negative values, values over
`50000`, and non-integer values fail configuration validation before source
synchronization starts.

The setting bounds the total number of unique document descriptors accumulated
across every page in one complete source scan. It does not change the descriptor
page ceiling: each page remains limited to `1000` descriptors. For example, a
source containing 5,835 matching documents can use `max_documents: 10000` and
will still be read as multiple bounded pages.

Choose the smallest limit that covers the expected source inventory. Higher
limits can increase synchronization memory, database work, and recovery time;
Knowl always retains the absolute `50000`-document durable-state ceiling. The
normalized effective limit participates in the source configuration digest. A
scan created under the previous digest is not resumed after the limit changes;
the last successful state remains authoritative if the new scan fails.

No database migration is required. Before rolling back to a Knowl version that
does not support this setting, remove `max_documents` from every source
configuration and validate the old configuration before restarting writers.

### llms.txt sources

The `llms-txt` source reads a public HTTPS `llms.txt` inventory and accepts the
listed Markdown pages through the normal source synchronization lifecycle. A
site URL resolves to its child `llms.txt`; a direct URL ending in `llms.txt`
is retained. Queries are preserved. Credentials, fragments, non-HTTPS URLs,
IP-literal hosts and wildcard allowlists fail configuration validation.

```yaml
knowl:
  sources:
    - id: wi-kg
      type: llms-txt
      llms_txt:
        url: https://wi.kg/
        allowed_hosts: []
      sync:
        on_start: false
        interval: 30m
        retry_initial: 30s
        retry_maximum: 5m
        max_documents: 1000
```

The manifest may use a single `Base URL:` declaration. Knowl follows only
Markdown links in file lists under second-level sections, normalizes and
deduplicates them, and never recursively crawls links inside an article.
Same-origin pages are allowed by default. Every other hostname must appear
exactly in `allowed_hosts`; redirects and Markdown alternates are checked by
the same policy. Environment proxies, cookies, credentials, authenticated
sites, browser rendering and HTML-to-Markdown conversion are not supported.

Article requests use `Accept: text/markdown, text/plain;q=0.9,
text/html;q=0.5`. The actual response `Content-Type` controls handling.
Markdown and plain UTF-8 bytes are preserved exactly. HTML is accepted only as
discovery for one `rel=alternate` Markdown representation. An explicitly
listed `llms-full.txt` is ignored in v1: it is neither fetched nor indexed, so
it cannot duplicate the individual pages.

One scan is bounded to a 1 MiB manifest, 4 MiB per article or inspected HTML,
64 MiB total transfer, five redirects, four concurrent fetch slots, 30 seconds
per request and ten minutes overall. `sync.max_documents` applies after URL
deduplication. Exceeding a bound fails the whole scan; the prior successful
snapshot remains authoritative and no partial inventory causes retirement.

ETag and Last-Modified are conditional-fetch hints. A valid `304` reuses only
the previously cached immutable bytes; revisions always come from SHA-256 of
the accepted body. The manifest is fetched again after the pages and must be
byte-identical before the snapshot is published. Stable failures are reported
as `invalid_manifest`, `unsupported_media`, `forbidden_target`,
`redirect_policy`, `limit`, `http_transient`, or `unstable_snapshot` without
including response bodies or resolved private addresses.

Use the existing `knowl source sync wi-kg` and `knowl source status wi-kg`
commands. Removing the configured source uses normal retirement. Before
downgrading to a binary without `llms-txt`, retire/remove all such owners; the
database migration intentionally refuses to discard remaining ownership.
The complete runnable example is
[`docs/examples/llms-txt-source.yaml`](examples/llms-txt-source.yaml).

Git sources use the same `source list`, `source sync`, `source status`,
scheduling, retry, and maintenance lifecycle as filesystem sources. They only
read HTTPS or SSH remotes and pin a complete scan to one immutable commit.
Credentials must be external: `auth.secret_env` supplies an HTTPS token or SSH
private key, while `auth.key_file` supplies an SSH key file. SSH configuration
must also provide host-bound public keys in `known_hosts`. Do not place secrets
in `remote`, `uri_base`, or `repository_id`.
Fallback `knowl://sources/...` provenance URIs escape names containing Unicode,
spaces, or invalid percent escapes. Existing canonical provenance URIs remain
stable when an accepted revision is replayed.

The default policy rejects non-fast-forward branch changes and moved tags while
preserving the last successful checkpoint and active catalog. Set
`allow_rewrite: true` to explicitly permit rewritten branch history. Set
`rebind_ack: true` only for the synchronization that intentionally adopts a new
repository identity or moved tag, then remove the acknowledgement. Git data
under `<workspace>/.knowl/cache/git/<source-id>` is a scoped bare cache: Knowl
fetches only the configured tracked ref, without unrelated branches or tags,
while retaining the ref's complete history and objects. After transfer, Git sources select paths matching `include` (default
`**/*.md`) and discard matches of `exclude` (default empty) before reading file
contents or paginating. Both use the same repository-relative glob syntax.
Changing either list changes the source configuration fingerprint. These
patterns do not limit network transfer. These directories are rebuildable cache, not
canonical evidence, and can be removed while Knowl is stopped. A cache created
by an older Knowl version may retain previously mirrored objects until it is
removed, but subsequent refreshes use the scoped tracked-ref fetch.
Azure DevOps SSH sources at `ssh.dev.azure.com` negotiate `multi_ack_detailed`
and request a complete pack for a changed tracked ref. This avoids empty Azure
responses and go-git's unsupported incremental acknowledgement exchange. An
unchanged ref skips pack transfer; configured transfer and cache limits still
apply to changed refs.
The defaults cap one pack transfer at 500 MiB and one source cache at 512 MiB;
override `max_transfer_bytes` and `max_cache_bytes` within the documented 8 GiB
maximum when repository size requires it.

Common `KNOWL_*` overrides include:

- `KNOWL_PROVIDER`
- `KNOWL_WORKSPACE_PATH`
- `KNOWL_STORAGE_TYPE`
- `KNOWL_STORAGE_SQLITE_PATH`
- `KNOWL_STORAGE_POSTGRES_DSN`
- `KNOWL_SERVER_LISTEN_ADDR`
- `KNOWL_OPERATOR_TOKEN`

## Optional web UI and operator reads

The web UI and operator read API are disabled by default. Add this overlay to
an existing valid provider/workspace configuration to enable them:

```yaml
knowl:
  web:
    enabled: true
    auth_mode: token
    access_mode: read_only
  server:
    listen_addr: 127.0.0.1:8080
  operator:
    token: ${KNOWL_OPERATOR_TOKEN}
```

Set `KNOWL_OPERATOR_TOKEN` to a local secret before starting the service. Keep
secret overrides in `.config/knowl/*.local.yaml` or the process environment;
do not commit them. Token and proxy Web modes reject an empty operator token;
public mode does not require one.
For embedded Go applications the corresponding fields are `Config.Web.Enabled`
and `Config.OperatorToken`. MCP stdio disables web access.

Open `http://127.0.0.1:8080/ui/` and enter the token in **Connect**. The public
shell and bundled assets contain no workspace data; fragments under
`/ui/fragments/*` and JSON reads under `/operator/v1/*` require the bearer
header. Disabled web routes return 404. Health probes remain public.

The browser keeps the token in memory for the current document. Reload,
**Disconnect**, or an authorization failure clears the connection. It is not
saved in cookies, local/session storage, browser URLs, or exported search JSON.
Data responses use `Cache-Control: no-store`. The operator token is accepted
only by facades configured for token authentication. Write capability is
separate: API/MCP must explicitly select `access_mode: read_write`; otherwise
ingest is denied and the MCP write tool is not registered. The read-only UI
does not change another facade's authority.

Keep local access on loopback. For remote access, terminate HTTPS at a trusted
reverse proxy and restrict direct access to the Go listener. Knowl serves HTTP
on this listener; it does not configure TLS certificates. Forward the bearer
header, and keep credentials and query strings out of proxy/access logs. Normal
browsing loads assets locally and does not automatically fetch upstream URLs
or remote images. A deliberate **Open original** click navigates to the allowed
HTTP/HTTPS URL without forwarding the operator token.

The [web UI guide](web-ui.md) covers all four screens and a source-to-wiki
walkthrough. The [operator OpenAPI contract](../api/openapi/operator.yaml)
defines eight read routes:

| Path (all `GET`) | Purpose |
| --- | --- |
| `/operator/v1/catalogs` | Read direct catalog children; optional `parent_id` |
| `/operator/v1/pages` | List current factual page summaries |
| `/operator/v1/page?page_id=...` | Read one current canonical page |
| `/operator/v1/source-revision?source_ref=...` | Read immutable accepted text |
| `/operator/v1/sources` | List configured sources and saved status |
| `/operator/v1/sources/{source_id}` | Read source status and document inventory |
| `/operator/v1/operations` | List stored operations; optional `status` and `source_id` |
| `/operator/v1/source-retirement?adapter=...&source_id=...` | Read typed retirement progress for one exact owner |

Lists default to 50 items, accept `limit` from 1 through 100, and return an
optional `next_cursor`. The UI starts Operations at 10 rows. Continue with the
same route, filter, and limit; cursors are opaque, bounded to 8 KiB, and become
invalid after a host restart. Canonical catalog/page continuations also bind to
the current snapshot. Refresh from the first page if it changes. Requests
cannot select another scope or workspace. Unknown/duplicate parameters, GET
bodies, and total query strings over 16 KiB are rejected. Bounded workspace
reads use the existing read limits; an unavailable saved source is reported
without fetching an upstream substitute.

Source synchronization, accepted data, and completed knowledge processing are
separate facts. A successful sync may still have queued or failed maintenance;
a later failed scan preserves prior accepted revisions and the last successful
sync. Only a stored reconciled tombstone confirms deletion. Operations show
saved attempt reports where available; selected context is what the maintainer
read, not a changed-page list. Older operations may have no reports. Missing
reports mean unavailable, rather than failed retrieval or zero work.

## Synchronization history and disk space

Before upgrading, stop all writers and take a verified backup of the workspace
and database. Test restoring it separately. Leave free space for migration
indexes, the SQLite WAL or PostgreSQL WAL, and ongoing syncs. Old binaries
cannot interpret expired staging. Rolling back after cleanup starts requires
restoring the backup. A schema downgrade cannot recreate discarded rows.

After migration and initial recovery, opening a Host starts background cleanup
even when no sources are scheduled. Commands that open a Host can trigger
cleanup. Every manual or scheduled sync attempt signals the worker again,
including failed attempts. Hosts using the same configured database path or
connection string in one process share a worker. A standalone migration only
changes the schema. Keep a Host running to drain an existing backlog.

For each scope and source, Knowl retains the last successful staging set and
all runs needed for recovery, including pending source readiness. It keeps
summaries, errors, checkpoints and current document heads. Once cleanup starts
for a historical run, ScanDocuments and PreparedSync return
`app.ErrSyncStateTransition` for it. Reactivating an owner can require a new
sync. History summaries still grow with the number of attempts.

Each transaction removes at most 1,024 rows across `knowl_sync_seen` and
`knowl_sync_candidates`. Interrupted work resumes on retry or restart. If
a batch fails, check database availability, disk space and lock contention.
The worker logs a warning and retries after a minute. To check progress on a
quiet database, compare these counts over time. Large tables can make exact
counts expensive.

```sql
SELECT staging_state, count(*) FROM knowl_sync_runs GROUP BY staging_state;
SELECT count(*) FROM knowl_sync_seen;
SELECT count(*) FROM knowl_sync_candidates;
```

State 0 is readable, 1 is being removed, and 2 is complete. Expect protected
rows to remain. SQLite reuses freed pages without automatically shrinking the
file. Knowl does not run VACUUM during cleanup.

## Optional embeddings

Search configuration, full-page coverage, external APIs, local TEI and rebuild
recovery are documented in the [search guide](search.md). Embeddings are optional
and independent of the maintainer and deployment method.

## Database schema migrations

SQLite and PostgreSQL apply all required pending Goose migrations automatically
during ordinary startup, before listeners or workers start. A required migration
or schema-validation error stops startup; lexical fallback does not bypass it.
New migrations are SQL Goose; the released historical Go migration 19 remains
part of the embedded Knowl migration set. Routine installs/upgrades do not need
a separate Goose executable or manual history-table selection.

For optional database-only administration, stop all writers/hosts and take
database plus canonical/raw backups first. Use the same configuration as the
application:

```bash
knowl migrate up
```

Up applies all pending required migrations; an up-to-date database is a no-op.
`--config-dir` and `--profile` select configuration as usual, for example:

```bash
knowl --config-dir /path/to/config-root --profile production migrate up
```

Storage selection uses `knowl.storage`; relative SQLite paths resolve against
the configured workspace. PostgreSQL with embeddings enabled requires
operator-provisioned pgvector; lexical-only PostgreSQL does not. See
[PostgreSQL permissions and recovery](postgres.md).

The commands only migrate the database and exit. They do not start HTTP/MCP,
workers or source synchronization, inspect canonical wiki content, resolve
model/embedding credentials, call those providers or rebuild projections.
Ordinary configuration parsing and shape validation still apply. Migrations
may invalidate derived projections; normal application startup subsequently
prepares those projections.

Success prints JSON containing `backend`, `direction` and executed `steps`,
each with `stream` and `version`. For example, repeated Up on current SQLite:

```json
{"backend":"sqlite","direction":"up","steps":[]}
```

For deliberate rollback, stop all writers/hosts, back up canonical/raw data and
the database, and select a compatible binary/configuration before running:

```bash
knowl migrate down
```

Down reverses one last migration, not the whole upgrade. PostgreSQL reverses
one optional-vector migration first when applied, otherwise one base migration,
even if embeddings are now disabled. At zero applied migrations it is a no-op;
it never implicitly runs Up. Down can discard schema/data. Migration locks do
not make live application writes safe. Starting the current binary afterward
automatically reapplies pending required Up migrations; do not restart it in
the middle of an intended downgrade.

Schema 28 adds recovery-only retirement identity and its bounded private audit
payload. Stop all writers and back up the operational database and matching
workspace before upgrading; ordinary startup applies the migration. Its Down
refuses to discard any recorded recovery proof, including proof retained after
that owner was genuinely reactivated. Keep the upgraded database and roll
forward, or restore the matching backup with a compatible binary while writers
remain stopped. A binary downgrade alone is not a coherent rollback.

Failures return a nonzero exit and no success JSON. Earlier Up steps may already
have committed before a later failure; correct the cause and retry using real
Goose history. Unknown or corrupt history is not automatically repaired. Keep
database credentials in protected config/environment, not command arguments.
The separate `migrate okf-v0.2` command below changes canonical content, not
just database schema.

## Supported operator workflow

Local workspace bootstrap:

```bash
go build -o knowl ./cmd/knowl
./knowl bootstrap wiki /path/to/wiki
# or: ./knowl bootstrap obsidian /path/to/vault
# or: ./knowl bootstrap okf /path/to/okf-bundle
```

Bootstrap retains its fresh-workspace guard but now performs exactly one shared
source sync using ID `bootstrap-wiki`, `bootstrap-obsidian`, or `bootstrap-okf`.
The `okf` flavor validates and preserves OKF v0.2 metadata, reserved controls,
Unicode paths, and standard concept links. A missing version is treated as v0.2;
another declared version is consumed best-effort and reported in the sync
result under `diagnostics`. A newly generated config includes a provider and
retains that source for later operation. If an operator-owned config already
exists, bootstrap does not rewrite it; add the source entry there before using
ongoing source commands. Ordinary source sync accepts existing workspaces,
stores source revisions only in `raw/`, and queues durable maintainer
operations. It never copies source content into `wiki/`. Bootstrap is optional;
an operator may initialize an empty workspace and sync configured sources later.

To convert a legacy canonical workspace, stop active writers, back it up, and
run `./knowl migrate okf-v0.2`. Migration is explicit and idempotent; startup,
`retrieve`, and `source status` never perform it. Validate and inspect retrieval
afterward before retiring a backup. See [workspace semantics](workspace.md) for
the recovery and archive contract.

The operational-store migration that adds generic hierarchy operations is
additive in both SQLite and PostgreSQL and leaves existing source operation IDs,
descriptors, leases, and statuses unchanged. Downgrading to an older Knowl
binary is safe only before any hierarchy operation row exists. After the first
reconcile, restore the pre-upgrade operational database for a binary rollback;
the canonical Markdown workspace remains portable and can rebuild a fresh
projection.

Empty workspace initialization:

```bash
./knowl init
./knowl validate
./knowl start
```

For container prerequisites, provider credentials and startup commands, follow
the [service quickstart](service.md#build-and-run).

The CLI commands `retrieve`, `ingest`, and `operation` are one-shot operator
wrappers over the same service semantics. Source controls run directly against
an in-process Host without starting HTTP or scheduled runners:

```bash
./knowl source list
./knowl source sync engineering
./knowl source sync --all
./knowl source status engineering
./knowl source retry engineering --failure-class provider --dry-run
./knowl source status fastronome-wiki --retirement-adapter wiki-filesystem
./knowl source retry fastronome-wiki --retirement-adapter wiki-filesystem --page-id concepts/example --dry-run
```

### Gradual source retirement status and recovery

Configuration reconciliation keys owners by exact adapter and source ID. When
an owner disappears it moves from `active` to `retiring` before page work can
run. If the same configuration change adds another owner, every addition in
that change must finish its own accepted sync and durable maintenance-readiness
checkpoint before cleanup starts. This ordering applies to ordinary retirement.
Removing an owner without an addition is a pure deletion and needs no such gate.

To protect predecessor evidence before replacing an adapter, declare exact
owners on the successor in the same scope. For example, under `knowl`:

```yaml
sources:
  - id: wiki
    type: git
    git: {remote: https://example.org/wiki.git, ref: refs/heads/main}
    supersedes: [{adapter: wiki-filesystem, id: wiki}, {adapter: git, id: old}]
```

This protects both predecessors while acceptance is pending, even if Git is
unavailable. The declaration alone grants no citation authority and does not
change Git identity. Only `adapter` and `id` are valid in each entry. Self-links,
cycles and two successors claiming the same predecessor in one scope are
invalid. For example, another source in this scope cannot also declare
`{adapter: git, id: old}`. Stop older writers before upgrading and restore the
matching database and workspace backup if rolling back.

A successful full sync activates a declared handoff once all live textual
documents have exact durable maintenance reservations. A failed reservation
from an earlier policy qualifies when the bound operation and descriptor
still match. Activation keeps failed operations failed and leaves ordinary
readiness unchanged. Missing evidence or a changed declaration keeps the
handoff pending until a matching sync completes.

For a missing predecessor, the worker also verifies a current page citation,
the accepted operation and the original raw bytes before recording the
handoff. The successor run and the predecessor’s `superseded` state are
recorded together. Scheduled sync stops for that owner. Existing pages remain
searchable and may retain their own citations. Copying a citation to another
page or restoring a removed citation fails validation. Removing the declaration
before activation cancels the pending handoff. Removing it after activation
pauses work across restarts and keeps the predecessor protected. Restore the
same declaration to resume after inventory verification. Existing results
and historical evidence remain available.

Inspect the successor with `knowl source status wiki` or
`GET /operator/v1/sources/wiki`. For an existing predecessor use
`knowl source status wiki --retirement-adapter wiki-filesystem` or
`GET /operator/v1/source-retirement?adapter=wiki-filesystem&source_id=wiki`.
The optional `transfers` array covers the selected scope, independently of
document pagination. A pending declaration can appear on the successor
before the first sync or before historical discovery creates an owner.

Each entry identifies both adapters and source IDs. The phase progresses
from `pending` through `transferring` and `retiring` to `completed`. A withdrawn
active declaration shows `paused`. Only terminal lifecycle evidence confirms
completion. `scan_complete` describes the current discovery round.

- Add `queued` (including running work), `pending_projection`, `acknowledged`,
  `blocked` and `unknown` for the observed pages of one binding. Shared pages
  can occur in several bindings. Pending projection includes acknowledgement
  after indexing. Pages retaining unresolved citations count as blocked once
  acknowledged.
- `exact`, `rename`, `changed` and `unresolved` classify original citation
  occurrences once each, even before publication. `unclassified` counts
  observed pages lacking a classification and overlaps the page totals.
- `automatic_retries` counts effective automatic requeues over the binding
  generation. If several predecessors contribute to a triggering commit,
  the first matching adapter and ID in lexical order gets the credit.
  Duplicate acknowledgements and manual retries contribute nothing.
- Inspect `blockers` for retained references, failed reviews or missing
  evidence. `transfer.evidence_unknown` can indicate older records predating
  the summary. Keep the history intact and verify current sources before
  taking action. To roll back the presentation, retain the additive database
  column and use a client that ignores the optional summary.

Discovery runs in bounded windows. A page shared by several predecessors
gets one reservation per page revision and verified set of owners. An expired
claim can be reclaimed. The worker transfers all eligible citations on a page in one edit.
Matching IDs with unchanged bytes and unique renames preserve the page body.
A changed document with the same ID takes priority over copies of its old
content. For a move with edits, declare exact document IDs on a successor
with one predecessor. Use the spelling stored by the adapter, including
case and percent escapes.

```yaml
supersedes:
  - adapter: wiki-filesystem
    id: wiki
document_renames:
  - from: Guide/Old.md
    to: Reference/New.md
```

Knowl checks the original ID first, then a declared destination, then a
unique digest match when no mapping applies. An absent declared destination
keeps the original citation. Several documents may converge on one revision.
During a rebuild, existing successor citations also follow the current ID or
its declared destination. A missing successor document blocks the rebuild.
Changing mappings restarts discovery without changing the Git sync identity.

When evidence changes, the maintainer receives the operator schema, original
page and verified texts for the resulting citation set. It rewrites the entire
Markdown body, including tables, links and inline code. Knowl renders the
frontmatter and deduplicates references. Failed reviews leave the page intact.
Migration 42 restarts discovery for superseded owners without replaying
committed writes. Save the mapping configuration before downgrading.
Missing or ambiguous matches retain their references. Transfer work never
deletes a page.

Each publication checks current source authority, page revision and lease.
After an interruption the worker resumes the staged edit or replays indexing
from the committed revision. Completion requires successful indexing. Stop
new claims and drain committed recovery before downgrading.

After indexing, Knowl automatically retries a failed maintenance operation
only when every diagnostic is `retirement.unowned_ref` and each exact page
and predecessor in that scope has a verified replacement with no remaining
reference to that predecessor. The document revision and maintenance
reservation must still be current, with no active lease. Ambiguous or
missing evidence, mixed failures and unrelated operations stay gated.

Migration 00038 persists page confirmations across restarts. The worker
records the consumed set on the operation in the same transaction that
makes it runnable. If the operation fails again, the same set cannot trigger
another automatic retry. The scheduler discovers queued work on restart even
if the wake signal was lost. Explicit `knowl source retry` still uses the
operator’s filters and manual retry counter. Preserve confirmations and
consumed markers when restoring a backup.

A predecessor moves from `superseded` to
`retiring` and then to `deleted` only after a separate full scan at each
step finds no references and outstanding publishers have drained. A completed
binding remains terminal if the declaration changes.
Restore a matching pre-upgrade backup and binary to roll back an activated
handoff.

Outside a declared handoff, a historical owner can be absent from lifecycle state, for example after an
adapter change predating lifecycle bootstrap. The regular retirement worker
also scans durable accepted source operations in bounded operation-ID windows.
It creates a missing exact owner as `retiring` only when that operation matches
an accepted descriptor cited by a current canonical page and the original
immutable raw bytes still match their digest. The worker rechecks the page
under the shared apply fence and inserts against the current authority. It
preserves existing active, retiring and deleted rows. No alias, additional
configuration, recovery command or externally supplied proof is involved.

Historical configuration identity remains unknown: the recovered row has an
empty `ConfigDigest` and a separate `RecoveryProofDigest`; status exposes the
optional `recovery_proof_digest`. That proof authorizes retirement only. Its
bounded canonical preimage remains private durable audit metadata even if the
page later disappears or a genuine configured activation clears the live proof
binding. Raw revisions and accepted operation history remain intact.

Ordinary recovery conservatively waits for all current active owners' accepted-sync
readiness. Readiness means sync acceptance and durable maintenance reservation
(or replay/convergence), not that every maintenance operation has committed.
Queued or failed maintenance may still need the retirement to finish first.
This recovery gate does not change the normal replacement ordering above.

Retirement is deliberately gradual. Status may show unchanged canonical pages
that still cite the retiring owner at the same time as committed pages that no
longer cite it. `operations.pending`, `planned`, `applying`,
`projection_pending`, `committed`, and `failed` count bounded page units for the
current retirement generation. Discovery reports an opaque cursor, EOF state,
round matches, and the currently verified remaining-reference count. The owner
becomes `deleted` only after no pending/applying/projection work can publish and
a complete authoritative canonical verification round finds zero refs.

Use the adapter-qualified status command or `GET
/operator/v1/source-retirement?adapter=...&source_id=...`; ordinary source
status remains the sync/document view. A blocker distinguishes replacement
readiness, remaining refs, pending work, and failed work. Diagnostic samples are
bounded and retain stable page paths and dependency targets. In particular,
`plan.empty_safe_subset` remains the summary failure while its accumulated
`citation.plan_missing`, `citation.unknown_source`,
`citation.lineage_removed`, `citation.source_retiring`, and
`catalog.dependency_rejected` reasons remain attached to the page operation.

Ordinary maintenance and provenance-bearing catalog writes use the same source
authority fence. A queued stage is rejected if its exact source retires before
publication; changing that owner's configuration or restoring it as a new
activation rejects the old stage with `citation.source_authority_changed`.
Unrelated source configuration changes do not invalidate an otherwise current
stage. Once canonical publication has committed, journal and projection replay
complete even if source authority subsequently changes.

On startup Knowl checks older wiki-filesystem manifests that lack a source
document. The raw bytes must match the manifest digest. A matching accepted
operation in the same scope must provide an unambiguous document with the same
identity, revision, media type, digest and manifest location. The verified
document is used in memory only. Keep the original operational database with
the workspace when restoring these sources.

For a missing historical owner, leave the normal worker running and inspect
adapter-qualified status again after discovery. Before discovery it can still
report `retirement.unowned_ref`; this does not create a lifecycle row. Missing
or mismatched manifests/raw bytes, malformed provenance and stale page
preimages block recovery without scheduling cleanup. The coordinator returns
typed errors such as `ErrSourceLifecycleInvalid`, `ErrRetirementPageStale` or a
`CanonicalProvenanceFailure`; these are not proof fields to supply through the
CLI. Inspect the reported failure and restore authentic missing evidence from
a coherent backup when appropriate. Do not manufacture configuration digests,
relabel adapters or insert lifecycle rows manually. Once the owner exists,
use ordinary retirement status and page retry:

```bash
./knowl source status legacy-docs --retirement-adapter wiki-filesystem
./knowl source retry legacy-docs --retirement-adapter wiki-filesystem --page-id concepts/example --dry-run
./knowl source retry legacy-docs --retirement-adapter wiki-filesystem --page-id concepts/example
```

Keep the normal worker (`./knowl start`) running to execute queued work. Mixed
pages are rewritten from current configured active evidence and valid accepted
application/inline evidence, which needs no configured owner. Old-only pages
are deleted through ordinary retirement. Neither outcome deletes immutable raw
history. A failed ordinary source operation can then be inspected and retried
with its existing `source status` / `source retry` workflow; retry does not
substitute for retirement discovery.

Preview a page-specific retry first, then requeue it through the same command
without `--dry-run`. Omitting `--page-id` targets all failed page operations for
that exact retiring owner; completed operations are not reopened. Restart also
resumes durable pending work, canonical journal recovery, and projection replay
without manual SQL or workspace edits. Per discovery call the implementation
returns at most 32 affected pages, examines at most 1,024 canonical entries,
and enforces a 100,000-page round ceiling. One page keeps the normal 32-file,
256 KiB-per-file and 64-ref plan limits; active retirement evidence is limited
to 64 refs and 4 MiB.

Rollback restores the exact removed source to configuration. New claims are
fenced by the changed lifecycle generation; already reconciled pages are not
globally rolled back and normal maintenance may rebuild them. After retirement
has begun, stop all writers before running an older binary and prefer roll
forward: older code does not enforce retiring-ref publication authority. The
supported deployment has one Host/coordinator for each workspace writer set;
multi-process writers sharing the filesystem need external serialization.

Document deletion inside a successful scan remains a document tombstone only.
It retains immutable raw history and does not retire a source that is still in
configuration.

To run a complete one-shot knowledge processing cycle (synchronize sources, drain
queued maintenance operations to completion, and optionally reconcile semantic OKF
hierarchy) without running a persistent daemon:

```bash
./knowl run
# or restrict to one source:
./knowl run --source engineering
# or skip optional phases:
./knowl run --no-sync
./knowl run --no-hierarchy
```


To explicitly replace a valid flat root with source-independent semantic
catalogs, stop other writers and run:

```bash
./knowl hierarchy reconcile
./knowl validate
```

This command constructs the normal
provider, workspace, and selected store in process, claims exactly its reserved
hierarchy operation, and does not start HTTP, the general operation scheduler,
source jobs, or configured `on_start` synchronization. Output is structured
JSON. A changed result includes its generation and affected catalog/log files;
a converged replay returns `"changed":false` and leaves the canonical digest
unchanged.

If planning failed before a plan was staged (for example,
`provider_output_exhausted` with `hierarchy_plan_invalid`), preview and retry that
operation explicitly:

```bash
./knowl hierarchy retry <operation-id> --dry-run
./knowl hierarchy retry <operation-id>
./knowl hierarchy reconcile
./knowl validate
```

The preview returns JSON without changing state or invoking the provider. The
retry atomically archives the failed attempt and requeues the same operation;
`reconcile` claims it and invokes planning again. The schema, snapshot, and
planner/output policy must still match. Active, committed, wrong-kind, stale,
and already staged operations are rejected. Existing staged work follows the
normal replay path rather than replacing its plan. No database edits or catalog
changes are required to reset a failed planning attempt.

Migration 29 adds durable hierarchy retry history to SQLite and PostgreSQL.
Work-attempt and manual-retry counters remain cumulative. Previous failures,
correction summaries, and structured graph diagnostics survive later attempts;
stores expose the latest 100 records through `HierarchyRetryHistory`. Graph
failures include bounded diagnostic codes, paths, and targets, such as
`hierarchy.missing_child`, without storing provider candidate text.

Operational execution budgets are configured independently from model planning:

```yaml
knowl:
  timeouts:
    projection_rebuild: 60m
    hierarchy: 65m
```

`projection_rebuild` bounds an explicit rebuild or one-shot drain. The long-running
host applies the same deadline to each background worker turn and checkpoints
progress across turns. Its default is 15 minutes. A growing scope can take
longer overall without changing this setting.
`hierarchy` bounds the complete explicit reconciliation, including slot admission,
planning, canonical commit and publication. When omitted or zero, it defaults to
the projection budget plus five minutes (20 minutes with default settings).
An explicit positive hierarchy duration overrides this derived value; choose it
large enough for both planning and publication. Negative durations and overflow
of the derived budget are rejected. A shorter caller deadline still wins.

The model's existing five-minute correction deadline is unchanged. Operational
timeouts do not change model-space or maintenance-generation identity and do not
requeue already committed documents. Match startup probes and deployment rollout
budgets to the configured full-build time. Builds remain atomic and restartable,
but currently do not checkpoint individual embedding batches: inspect the saved
operation and use native recovery after a timeout instead of editing the database.

Planner identity includes `hierarchy-v3` and the effective output policy in the
durable operation identity. Planning uses deterministically ordered,
bounded page metadata, excerpts, current memberships, and the schema digest;
schema content, raw source bodies, provenance, and source-native paths are not
taxonomy input. The digest binds the operation to the current operator policy;
it does not cause hierarchy planning to interpret that policy. The maintainer
treats type and technology as supporting signals, recursively
decomposes broad heterogeneous subjects, permits sparse secondary membership for
cross-cutting pages, and tries to reuse suitable current semantic structure.
The same bounded output correction applies as for source planning.
Semantic quality remains provider-dependent. Only this explicit command can
apply the result; startup and source synchronization do not reconcile catalogs.

Generated hierarchy controls are restricted to `wiki/index.md` and
`wiki/catalogs/**/index.md`. Ordinary concepts and `raw/` evidence are preserved
byte-for-byte. Planning is all-or-nothing and bounded: 1,024 pages, 1,024
catalogs, 16,384 edges, depth 16, 4 MiB input, 4,096 excerpt characters per
page, 1 MiB plan output, 1,024 edits, 256 KiB per catalog, and a 1 MiB manifest.
The command fails closed on a stale snapshot, invalid/incomplete graph, unsafe
path, an empty generated non-root catalog, or exceeded value and returns the
wrapped cause. An empty root is valid only for an empty wiki. See
[workspace semantics](workspace.md#explicit-semantic-hierarchy-reconciliation)
for ownership and recovery details.

These commands are operator conveniences, not the primary agent integration
surface. Source management is not exposed as an MCP tool.

`on_start` attempts are asynchronous. Each enabled source has independent
interval and capped retry state; a source cannot overlap itself, while different
sources can progress independently. A failed source leaves readiness and last
successful retrieval snapshots available. Inspect `source status` for durable
last-attempt/last-success state. After restart, recovery converges staged source
work before readiness.

A successful sync reports raw acceptance and maintenance reservation, not LLM
completion. `source status` reports bounded maintenance counts and samples for
queued, retrying, replayed, committed, and failed operations. Each sample
correlates the source document/revision with its operation ID. It also reports
the bounded `generation_prefix`, `work_attempt`, `retry_attempt`,
`manual_retry_count`, and, when applicable, `failure_class`, a stable safe
`failure_reason`, and `next_retry_at`. Source
bodies, prompts, provider error text, credentials, and raw provider output are
never included.

The default per-document maintenance read ceiling is 262,144 characters, still
bounded by the 4 MiB per-document byte limit. Changing that ceiling or another
output-affecting maintenance rule changes the policy generation and makes an
unchanged document eligible once under the new generation.

### Source maintenance context and navigation

Source maintenance v6 separates complete catalog navigation from selected
factual pages. The factual read limit defaults to 20 pages; catalog count does
not consume that allowance. The model receives `catalogs` as compact
path/digest/title/children nodes and `catalog_limits` as effective bounds.
Catalog Markdown is retained by the application, which preserves it when
rendering additive navigation.

`pkg/knowl/types.CatalogLimits` has these finite local defaults:

| Go field / JSON field | Default | Measures |
| --- | --- | --- |
| `MaxCatalogs` / `max_catalogs` | 1,024 | All catalogs, including root |
| `MaxEdges` / `max_edges` | 16,384 | Unique internal child destinations per catalog, summed across catalogs |
| `MaxDepth` / `max_depth` | 16 | Longest catalog chain, including root |
| `MaxPathBytes` / `max_path_bytes` | 2,048 bytes | Canonical catalog and child paths |
| `MaxCatalogBytes` / `max_catalog_bytes` | 262,144 bytes | Each original or rendered catalog |
| `MaxSnapshotBytes` / `max_snapshot_bytes` | 4,194,304 bytes | All original or rendered catalog Markdown combined |
| `MaxInputBytes` / `max_input_bytes` | 4,194,304 bytes | Serialized JSON catalog graph |

These are ceilings, not measured production capacity. Catalog input is complete
or rejected before inference; it is never truncated to fit. Proposed additions
must satisfy final graph bounds. Generated catalog files and factual edits also
share the plan defaults of 32 files and 256 KiB per file. Filesystem validation
and preconditions still apply.

Embedded Go callers set `knowl.Config.IngestOptions.CatalogLimits` using
`pkg/knowl/types.CatalogLimits`. An entirely zero value selects all defaults.
For custom limits, supply all seven positive fields; partially populated values
are invalid, and `MaxPathBytes` cannot exceed 2,048. The CLI uses the defaults;
its YAML does not expose `knowl.ingest` or `knowl.maintenance` sections.

Update custom maintainers and supplied-plan callers for `source-maintenance-v6`.
Ordinary page edits still carry schema/source provenance and existing digests.
Use `catalog_additions` for navigation. For example, this fragment adds a new
subject catalog and links an ordinary page created in the same plan:

```json
{
  "catalog_additions": [
    {
      "path": "wiki/index.md",
      "expected_digest": "<copy the root digest from input.catalogs>",
      "children": ["wiki/catalogs/storage/index.md"]
    },
    {
      "path": "wiki/catalogs/storage/index.md",
      "title": "Storage",
      "children": ["wiki/entities/storage.md"]
    }
  ]
}
```

A complete source response also includes `schema_digest`, `source_refs` and
`edits`. Existing catalogs require the exact original digest and omit `title`;
new catalogs omit the digest and require a nonempty single-line title and
children. Membership already present produces no catalog mutation. Ingest
supports additions; use explicit hierarchy reconciliation to restructure
navigation. A raw catalog FileEdit is rejected rather than converted.

#### Complete source request budget

The default and supported local maximum is **4,194,304 UTF-8 bytes (4 MiB)** for
the complete current source-maintenance user prompt. With the built-in runtime,
this includes the JSON envelope, full source, schema (including base64 for its
byte content), catalog graph, selected page metadata/provenance, instructions,
input/output schemas and structured-wrapper framing. JSON escaping counts.
This is not a token limit, backend HTTP payload measurement or session-history
capacity guarantee. Hierarchy has separate graph bounds and checks its complete
provider request, including correction feedback, against the runtime's input cap.

Embedded Go callers may set `knowl.Config.IngestOptions.InputLimits`, using
`pkg/knowl/types.MaintenanceInputLimits{MaxRequestBytes: ...}`. Zero selects the
default; custom values must be positive and at most 4,194,304. The effective cap
is the minimum of this value and the maintainer's declared capacity. The CLI
uses defaults and exposes no input-budget YAML option.

The built-in runtime reserves **128 bytes** within this cap for correction
feedback, including when extra turns are disabled. Initial request bytes plus
the reserve must fit. Diagnostics report the actual initial `used_bytes` and
the original full `max_bytes`; the reserve is not counted as bytes sent.
The application measures complete indispensable source/schema/catalog input
first. If it cannot fit with the declared reserve, the operation fails permanently
with class
`input_budget` and reason `required_input_limit` before factual reads, inference
or staging. Immutable raw is retained; canonical files are unchanged. Increase
a smaller embedded cap within the supported ceiling or reduce the indispensable
input before explicitly reserving work under the new policy. Nothing is
silently truncated.

Otherwise, first-seen ordinary candidates are read in existing context priority
order under the normal per-page/count/deadline limits. Controls and duplicates
do not consume the factual page allowance. Up to that many unique candidates
are considered, including omissions. Only complete fitting snapshots are kept;
a large omitted page does not prevent a later smaller page from fitting.
Read/parse failures remain errors. Serialized factual `Content` appears once;
`Body` remains in application snapshots and is omitted from the source wire.

Existing factual replacements require a complete included snapshot and its exact
`expected_digest`, including supplied `FilePlan` calls. An omitted existing page
cannot be edited even if its current digest is known. New pages retain existing
provenance, reachability and create preconditions; commit still rejects a later
human edit. Omission can reduce recall and does not guarantee semantic duplicate
or contradiction detection.

The built-in runtime implements the optional `app.MaintenanceRequestSizer` port.
`RequestBudget()` declares positive `MaxBytes`, bounded `ReservedBytes` and a
non-secret, nonempty printable
`FormatVersion` of at most 256 UTF-8 bytes, captured once at service construction.
`RequestBytes(ctx, input)` must measure the complete current request without
building a runtime, downloading or inferring. Invalid declarations fail before
source acceptance/reservation. A plain custom maintainer without this port
assumes `app.EncodeSourceMaintenanceRequest`'s shared JSON envelope only. Custom
maintainers that add a wrapper must implement the port to cover its full size.
The built-in runtime compares the actual wrapped prompt with the effective cap
before invoking its inner agent; unexpected wrapper overflow remains a safe
`provider_input_limit` failure.

`IngestResult.Budget` carries transient typed `MaxBytes`, `UsedBytes`,
`IncludedCount` and `OmittedCount` when exact accepted-request or partial-prefix
usage was measured, including failed preparation or provider calls. It contains
no raw text or prompt. Saved-stage/terminal replay need not reconstruct this
compatibility field. The stored `details.context.budget` exposes measured fitting
facts through HTTP/MCP and can represent an unknown exact size; see
[operation details](#operation-details). The budget bounds the current request,
not total process memory: workspace inspection still snapshots canonical content
and encoding uses temporary allocations.

#### Source signals

Context selection uses parsed title, tags, headings and the bounded beginning
of eligible prose. A source may start with exact `---` delimiter lines around
YAML frontmatter (LF or CRLF). `title` must be a string and `tags` a sequence of
strings; other keys are ignored after structural validation. It need not be a
complete OKF document. For example:

```markdown
---
title: Session retention
tags: [storage, durability]
---
# Operational decision

Keep session records durable across restarts.
```

A usable metadata title wins; otherwise extraction uses the first eligible
ATX heading (`#` through `######` followed by an ASCII space/tab), Setext heading
(a prose line followed by an `=` or `-` underline), or first eligible nonempty
prose line. Backtick/tilde fences of at least three markers at up to three
ASCII spaces of indentation exclude code until a matching closer of at least
the opening length. Indented code (four columns, with four-column tab stops)
is also excluded. Markdown structure uses ASCII spaces/tabs; the scanner does
not implement full CommonMark, HTML interpretation or inline rendering.

Malformed YAML, duplicate/non-string keys, aliases, merge keys, invalid
`title`/`tags` types, extra YAML documents or exceeded metadata bounds discard
all metadata signals and fall back to Markdown. A closed metadata block is
excluded from prose even when invalid. Unterminated frontmatter is treated as
ordinary Markdown; delimiter and horizontal-rule lines are excluded from
signals. Invalid UTF-8 fails before inference with class `source_signals`,
preserving the accepted immutable raw revision.

| Signal / parser limit | Fixed ceiling |
| --- | --- |
| Source read (defaults) | 4 MiB and 262,144 characters per document, under the configured read deadline |
| YAML metadata | 262,144 bytes, 16,384 nodes, nesting depth 64 |
| Title / each tag / each heading | 256 Unicode runes |
| Tags / headings examined | First 32 entries in each list |
| All semantic signals combined | 4,096 runes and 16,384 UTF-8 bytes |
| Lexical query | 32 distinct terms and 256 total term runes |

Signals retain first-seen spelling/order; tags and headings are deduplicated.
The combined budget is consumed in title, tags, headings, body order, and cuts
preserve UTF-8 boundaries. Useful evidence late in a source may be omitted.
These are bounded local defaults, not a semantic-recall guarantee. Fixed
signal/parser/query limits have no YAML settings. `SourceText` sent to the
provider is the complete accepted text within its separate read limits.

SQLite and PostgreSQL share this query policy. Source ID/adapter are used only
when semantic fields produce no usable lexical terms, not when a nonempty
query has no matches. Retrieval still uses the existing neighbor/root/recent
page budget and one generic multilingual path.

Embedded indexes receive the optional `SourceSummary.Tags`, `Headings` and
`Body` fields. Custom indexes must consume them to reproduce this selection
behavior. The slice fields make `SourceSummary` non-comparable in Go; callers
that previously used `==` must compare its fields explicitly.

#### Generic literal retrieval

SQLite and PostgreSQL use one fixed word policy: Unicode letters/numbers with
attached combining marks, normalized with NFC, generic lowercase, then NFC.
English/Russian case and canonical accents match; accents remain distinct.
`what` and `why` are ordinary searchable words. Full case folding, stemming,
transliteration and language-specific paths are outside this literal policy.
Inflection, plurals and paraphrases are measured limitations of lexical-only
retrieval. Normalization does not provide semantic recall; optional embeddings
add a semantic candidate channel independently.

Native indexes receive private reversible tokens for the normalized complete
words. Original title, tags, description, body and provenance stay intact;
retrieval excerpts use original character spans rather than native snippets.
Field priority remains title, tags, description, body. AND matches precede OR
fillers, duplicate pages are removed, and score ties use paths. Native scores,
rankings and PostgreSQL position limits can differ between backends.

Fixed direct-index bounds have no YAML settings:

| Input / result | Supported bound |
| --- | --- |
| Query passed to the index | Valid UTF-8, at most 65,536 raw bytes |
| Query terms | 32 distinct terms, 256 normalized runes combined |
| Examined raw source signals | Valid UTF-8, 65,536 bytes combined before clipping; first 32 tags and headings |
| Original semantic field | Valid UTF-8, 4,194,304 bytes per title/tags/description/body field |
| Derived page token streams | 524,288 bytes across all four fields; 8,192 distinct supported words |
| Queryable word | At most 256 normalized runes; longer words are excluded whole from the index |
| Source filter | At most 256 raw entries and 16 distinct validated source IDs, sorted/deduplicated |
| Direct-index snippet | Nonpositive character limit defaults to 4,096 runes; positive limits clamp at 262,144 |

`QueryService` retains its existing positive default read limits. The direct
snippet default bounds embedded calls that previously returned an entire page.
Invalid queries/source summaries and invalid projections return stable typed
errors; adapter `ErrInvalidProjection` aliases the shared projection sentinel.
A dense page can fit a file read yet exceed the derived limit. Rebuild then
fails atomically, preserving the previous scoped index/readiness and canonical
content. Supported words are never silently truncated to publish readiness.
These bounds are finite local ceilings, not production capacity measurements.

Migration `00015_generic_lexical` clears old FTS tokens / PostgreSQL vectors and
projection readiness, preserving original pages, links, provenance, operations,
source state and raw/canonical files. Startup rebuilds the derived projection
before serving readiness. PostgreSQL reuses its existing GIN index and stores
the vector explicitly with original values; it adds no encoded text columns.
On failure, correct the offending canonical page or configuration and retry the
existing rebuild/startup path. Down invalidates readiness; PostgreSQL restores
the earlier generated A/B/C/D vector, while SQLite recreates empty FTS. Stop
writers, pair the earlier binary with its schema/policy and rebuild before
resuming. Preserve raw and operation history.

#### Upgrading pending operations

Source-maintenance-v6 includes output-affecting retrieval policy in the maintenance
generation. Bounded correction additionally fingerprints effective support,
allowance, output/deadline limits and request reservation. The complete source
wire, request sizing and whole-page visibility
guards remain in force. Contract, schema, effective request cap/format identity,
read/plan/catalog limits, and embedding space/chunk/fusion/candidate/capacity/
failure policy identify the generation. Endpoints, credentials, CPU/runtime
settings and per-source measured usage are excluded.

Queued work that still needs a plan, including genuine v1-v5 and legacy
empty-generation work, fails before embedding or maintainer inference with class
`maintenance_policy` and reason `maintenance_policy_mismatch`. Automatic retry
and restart do not reinterpret its stored execution metadata.

Already validated concrete stages resume without new inference, including v1
catalog FileEdits and older policy stages. This also applies to authenticated
hierarchy stages after a planner/output-policy change; old hierarchy work without
a stage fails the descriptor guard before inference. Schema, provenance, original
digests and
atomic commit remain enforced. Their projection recovery publishes lexical
state without calling embeddings; dense repair is separate. Terminal replay
returns persisted outcomes and historical reports when present. Stale or corrupt
stages still fail under existing recovery rules.

For configured sources, inspect the mismatch and explicitly reserve work under
the current policy through the existing retry command:

```bash
./knowl source status engineering
./knowl source retry engineering --failure-class maintenance_policy --dry-run
./knowl source retry engineering --failure-class maintenance_policy
```

For a public text/URI ingestion, resubmit the same immutable input with the same
origin and idempotency key after updating the provider. Current generation
participates in reservation identity, so this creates or replays current-policy
work while preserving the historical operation and raw bytes. Embedded callers
can use the existing accepted-source reservation seam. No descriptor rewriting
or raw deletion is required. Stop writers before rolling back. Pre-v2 binaries
lack this mismatch guard and must not process newer queued work. A rollback
build that resumes operations must retain the compatibility checks; concrete
stages still require canonical preconditions. Preserve stored descriptors and
raw history.

Committed operations may include bounded `diagnostics` with only a stable
`code`, canonical `path`, and optional normalized `target`. An unresolved wiki
link is preserved only when the same normalized target exists in the accepted
immutable source; it is reported as `link.original_unresolved`. A generated
link without that source evidence remains invalid. If one generated document
has invalid provenance, Knowl withholds that document and any candidate catalog
closure that depends on it, records document-specific diagnostics, and may
commit and index the remaining safe subset. If no safe edit remains, or a
plan-wide/schema/path/bound/graph invariant fails, the operation fails without
publishing canonical content.

#### Bounded output correction

`knowl.output.max_corrections` accepts integer **0** or **1**. Omission defaults
to **1**; **0** permits only the initial generation. The same setting governs
source maintenance and explicit hierarchy planning. For example:

```yaml
knowl:
  output:
    max_corrections: 0
```

The built-in runtime can request one fresh complete replacement after malformed
JSON, schema/operation-branch rejection or full application-plan rejection.
These causes share one allowance: a valid first response uses one turn; a
replacement can make the total two. Every candidate passes the complete
application validator before staging. Correction uses the original captured
input and only one safe feedback code: `structured_output_invalid`,
`source_plan_invalid` or `hierarchy_plan_invalid`. Candidate text and validator
error messages are not copied into feedback. Existing validated safe-subset
behavior for document-specific warnings remains in force.

All turns share **1,048,576 output bytes (1 MiB)** and **five minutes** of total
planning time, including waiting for the runtime, lazy setup and inference.
These limits do not reset for a replacement. Earlier caller deadlines and
cancellation take precedence. Output accounting charges collector text across
turns, including streamed partial and final text; thought text is excluded.
Overflow reports only the accepted prefix. Input/transport/setup failures,
output overflow, timeout and cancellation do not trigger correction. Canonical
conflicts require existing explicit recovery; no automatic replan occurs.

Exhaustion, aggregate output overflow and the internal planning deadline are
permanent failures with reasons `provider_output_exhausted`,
`provider_output_limit` and `provider_output_deadline`. Earlier caller stops
retain their existing recoverability. Setting zero changes new-planning policy
identity; already authenticated stages still recover without inference.

Embedded callers use `Config.Output` or direct service options with
`types.OutputSettings`. Custom maintainers retain a single base call and report
`unavailable` physical counters unless they implement `app.ValidatingMaintainer`
or `app.ValidatingHierarchyMaintainer`. Supplied `FilePlan` is validated directly
and never invokes correction. See [operation details](#operation-details) for
durable evidence.

Transient provider build, transport, and execution failures are retried by the
operation scheduler. Each automatic retry cycle is limited to three total work
attempts. The first retry waits at least 30 seconds; later delays grow
exponentially with deterministic bounded positive jitter and never exceed five
minutes. The deadline and attempt counters are durable, so restarting Knowl does
not make work eligible early or reset its budget. Output correction happens
within one work attempt and does not increment scheduler retry counters.
Rejected output after the correction allowance is exhausted remains terminal;
the scheduler does not restart the correction sequence automatically.

`maintenance.counts.queued` covers non-terminal work that is ready now or is
currently claimed. `maintenance.counts.retrying` covers unleased non-terminal
work whose `next_retry_at` is in the future. `replayed` counts operations with
more than one durable work attempt and can overlap another outcome. `failed`
remains terminal until an operator explicitly recovers the operation.

### Recovering failed source maintenance

Deploy the corrected binary and let its additive store migration complete
before recovering historical failures. On each complete synchronization, Knowl
compares the current bounded maintenance-policy generation with the generation
stored for every unchanged document. An older committed operation or an older
terminal `source` failure receives one new current-generation operation.
`staging`, `provider`, unknown, and unrecognized failures remain unchanged until
an operator explicitly retries their class. Repeating a sync under the same
generation converges without creating work.

Reconciliation logs use the bounded fields `maintenance_trigger`
(`revision`, `policy`, or `unchanged`), `maintenance_outcome` (`queued`,
`replayed`, `converged`, or `manual_gate`), and a 16-character
`maintenance_generation`. They never include the policy payload, source body,
prompt, provider output, or credentials.

Start manual recovery with a class-filtered preview:

```bash
./knowl source status engineering
./knowl source retry engineering --failure-class provider --dry-run
```

The retry result is structured JSON with `source_id`, `dry_run`, `matched`,
`requeued`, `rejected`, `operation_ids`, and `truncated`. A preview returns the
same bounded eligible operation set without changing state, so `requeued` is
zero. Counts cover the complete match; `operation_ids` is limited to 100 entries
and `truncated` says whether more matched.

If the preview is expected, requeue exactly that failure class and observe it:

```bash
./knowl source retry engineering --failure-class provider
./knowl source status engineering
```

Repeat `--failure-class` to select more than one class only after each class's
root cause is fixed. A current-generation failure retries in place and preserves
its total work attempts. An older-generation failure creates one distinct
current-generation operation and leaves the historical failure unchanged. Both
paths start a fresh bounded retry cycle, increment `manual_retry_count`, and
wake the existing durable scheduler without starting source synchronization.
The request fails atomically, with a non-zero exit, if any selected candidate is
committed, stale, cross-scope, not source maintenance, or actively leased; no
candidate is requeued in that case. The JSON result still reports the bounded
candidate IDs and `rejected` count for safe diagnosis. Running the same command
again after a successful requeue matches no terminal operations and makes no
additional change.

Recover `provider` failures first. Re-run a preview and inspect status before
separately deciding whether corrected `source` or `staging` failures should be
requeued. Never use a broad multi-class retry merely to clear a red status.

For rollback, stop writers before reverting application binaries. The additive
generation columns and historical operations are safe to retain; do not remove
them while a newer writer may still create generation-bearing operations.

The maintainer builds one root-reachable semantic OKF wiki. Related evidence
from different sources may support the same page. Rich internal and operator
search retains all resolved `source_documents`; public retrieve returns one
optional deterministic citation per compact card. A source filter matches when
any supporting document belongs to that configured source. Legacy derived
`wiki/sources/<source_id>/**` trees are removed on that source's next successful
reconciliation without deleting raw history or curated pages.

## HTTP contract

Authoritative contract: [api/openapi/knowl.yaml](../api/openapi/knowl.yaml)

Business endpoints:

| Method | Path | Purpose |
| --- | --- | --- |
| `GET` | `/v1/retrieve?query=...` | Retrieve up to three compact evidence cards |
| `GET` | `/v1/pages/{page_id}` | Read one complete bounded page and its direct links |
| `POST` | `/v1/ingest` | Submit text or store a URI reference |
| `GET` | `/v1/operations/{operation_id}` | Read one durable public operation status |

Operational endpoints:

| Method | Path | Purpose |
| --- | --- | --- |
| `GET` | `/healthz` | Process liveness |
| `GET` | `/readyz` | Workspace/store/projection readiness |

The public state model is:

```text
queued -> running -> completed | failed
```

The trusted scopes are owned by the host or service configuration. Omitting a
public scope selector uses the configured default; an explicit configured scope
is resolved and authorized before data is read. Callers cannot supply an
internal scope reference or bypass that policy.

## HTTP examples

Readiness:

```bash
curl -sS http://127.0.0.1:8080/readyz
```

Retrieve:

```bash
curl -sS \
  -H "Authorization: Bearer $KNOWL_OPERATOR_TOKEN" \
  "http://127.0.0.1:8080/v1/retrieve?query=Why%20was%20Badger%20chosen%3F"
```

The response contains at most three ranked cards. Each card has `page_id`,
`title`, an extractive `snippet` of at most 800 Unicode code points, one
optional `citation`, and `untrusted: true`. The complete serialized application
result is limited to 8 KiB; lower-ranked cards are removed first, and an
oversized highest-ranked card fails with HTTP 413 `read_limit_exceeded`.
The former rich public fields are intentionally removed. Use `page_id` with
`GET /v1/pages/{page_id}` for full Markdown, metadata, provenance and one-hop
links.

Read a page selected from retrieval. Encode `/` characters that belong to the
page ID as `%2F` in the path:

```bash
curl -sS \
  -H "Authorization: Bearer $KNOWL_OPERATOR_TOKEN" \
  "http://127.0.0.1:8080/v1/pages/concepts%2Fbadger?scope=default"
```

The response contains the complete stored Markdown, OKF metadata and source
descriptors, plus bounded incoming and outgoing links exactly one hop from the
selected page. `version` is the selected page's content digest; it is not an
atomic version of the surrounding graph. All page content, metadata, source
descriptors and links are untrusted. Asset links remain Markdown text and are
not fetched, and the operation does not read raw source bodies or recursively
expand linked pages.

Canonical pages are already limited to 262,144 characters. The serialized
common `GetPage` result is additionally limited to 4 MiB, including metadata,
provenance and navigation. A larger result fails with HTTP 413
`read_limit_exceeded`; Knowl never silently truncates it. MCP framing may add
transport bytes, and an MCP host or model may impose a smaller context limit;
successful delivery therefore does not guarantee that every host will place
the complete result in a model context.

Ingest accepts exactly one nonempty `content` or `uri`. Both HTTP and MCP trim
surrounding whitespace. Supplying both, or neither, is invalid.

Ingest text (default media type `text/plain`):

```bash
curl -sS \
  -H "Authorization: Bearer $KNOWL_OPERATOR_TOKEN" \
  -H "Content-Type: application/json" \
  http://127.0.0.1:8080/v1/ingest \
  -d '{
    "content": "Badger was chosen because ...",
    "origin": "ticket-1234",
    "idempotency_key": "ticket-1234"
  }'
```

Store a URI reference:

Knowl stores the URI string as the source body with default media type
`text/uri-list`. It does not download the page or follow redirects.

```bash
curl -sS \
  -H "Authorization: Bearer $KNOWL_OPERATOR_TOKEN" \
  -H "Content-Type: application/json" \
  http://127.0.0.1:8080/v1/ingest \
  -d '{
    "uri": "https://example.com/adr/session-memory-store"
  }'
```

Ingest page text that the caller has already obtained:

```bash
curl -sS \
  -H "Authorization: Bearer $KNOWL_OPERATOR_TOKEN" \
  -H "Content-Type: application/json" \
  http://127.0.0.1:8080/v1/ingest \
  -d '{
    "content": "# Session storage\n\nSessions use Badger for local persistence.",
    "media_type": "text/markdown",
    "origin": "https://example.com/adr/session-memory-store",
    "idempotency_key": "adr-session-store-v1"
  }'
```

`origin` is a source identity hint, not a fetch instruction or automatically
populated structured citation URI. Use an idempotency key for the specific
source revision; changed content needs a different key.

Ingest returns a durable `operation_id` and its current status. Maintenance
runs in the background. Poll the returned ID until `completed` or `failed`:

```bash
curl -sS \
  -H "Authorization: Bearer $KNOWL_OPERATOR_TOKEN" \
  http://127.0.0.1:8080/v1/operations/op_01K...
```

### Operation details

`GET /v1/operations/{operation_id}` and MCP `knowl_operation` return matching
optional `details`. Existing `id`, `status`, `updated_at`, `failure` and top-level
`retrieval` fields remain available; statuses are still `queued`, `running`,
`completed` and `failed`. A classified failure can additionally include a stable
`failure.reason`, such as `required_input_limit`, without provider error text.

| Field | Meaning |
| --- | --- |
| `context.work_attempt`, `outcome` | Producing work attempt and measured result: `assembled`, `selection_failed` or `assembly_failed`. |
| `context.candidate_count` | Unique ordinary candidates eligible within the factual page allowance. Excludes controls and duplicates; does not count every unselected wiki page. |
| `context.catalog_count` | Catalogs observed after successful workspace inspection. |
| `context.pages` | Canonical page IDs, first actual selection reason (`lexical`, `vector`, `hybrid`, `neighbor`, `recent`, `unknown`) and disposition (`included`, `budget_omitted`, `pending`). |
| `context.entries_omitted` | Entries left out of the diagnostic list because of reporting bounds. This does not remove pages from the model input. |
| `context.budget` | Serialized request `max_bytes`, measured `used_bytes` when known, and actual `included_count`/`omitted_count`. Pending candidates are not budget omissions. |
| `context.vector_projection` | `not_checked`, `ready` or `invalid` as observed during that attempt, with a safe reason when applicable. It is not current projection readiness. |
| `retrieval`, `retrieval_attempt` | Actual requested/effective modes, safe reason, candidate/scan/omission counts, optional model-space fingerprint and producing attempt. |
| `correction` | Producing `work_attempt`, `max_corrections`, `max_output_bytes`, `deadline_nanos`, outcome and optional measured `turns`, `corrections`, `output_bytes`, last `validation_code`. |
| `plan` | Stored validated/staged SHA-256 digest and `file_count` when known; no edits or rationale. |
| `warnings`, `warnings_omitted` | Bounded application warning codes and safe relative identifiers; omitted warnings are counted separately. |
| `execution` | Stored `work_attempt`, `retry_attempt`, `manual_retry_count`, `apply_attempt` and optional scheduling `ready_at`. Apply attempts are not inference-call counts. |

The context snapshot is finalized once per work attempt, after assembly and
before inference, or before returning a measured selection/assembly failure.
`assembled` means the request was assembled; inference, validation or commit may
still fail afterward. A read failure midway through fitting retains the last
successfully measured accepted prefix and leaves unprocessed entries `pending`.
Measured indispensable-input overflow may show `used_bytes` above the cap. If
serializer preflight stopped exact measurement, `used_bytes` is absent.

Missing values mean unavailable, including old rows, unsupported custom adapters,
failures before selection and crashes before snapshot finalization. A queued
operation can have zero execution counters without context or a plan. Retries can
retain a snapshot from an older attempt; compare its `work_attempt` and
`retrieval_attempt` with `execution.work_attempt`. Polling and terminal replay read
stored facts without selection, embeddings or inference.

The correction report is finalized once before an accepted plan is staged, or
before returning a planning failure. Outcomes are `accepted`, `exhausted`,
`output_limit`, `deadline`, `canceled`, `provider_failed` and `unavailable`.
`turns` counts actual inner generation calls, `corrections` counts started calls
after the first, and `output_bytes` counts accepted-prefix text across those
calls. A measured setup failure can have zero turns; a custom adapter with no
measurements omits all three counters. Compare its producing `work_attempt`
with `execution.work_attempt` when a historical report survives recovery.
A crash before finalization can leave correction absent. The built-in store
write has a five-second durable timeout; an accepted-report write failure stops
staging, and a rejected-report write failure preserves the original planning error.

Context reports are limited to 32 KiB and 100 listed candidates. Identifiers are
limited to 2,048 UTF-8 bytes. Retrieval retains its 2 KiB bound; warnings retain
their 64-entry/32 KiB bound. Complete serialized details stay below 96 KiB.
Correction adds at most 1 KiB of content-free facts within that combined bound.
Canonical page names are visible to callers already authorized for the trusted
scope. Source bodies, queries, prompts, edits, rationale, provider messages,
credentials and endpoints are excluded.

SQLite and PostgreSQL retain these facts across restart. Preserve the operational
database for historical diagnostics. Migration 17 adds nullable context and file
count columns; its downgrade drops those new facts while retaining plan digests,
existing reports/counters and canonical content. Old digest-only rows have an
unknown file count. Opaque legacy digests remain readable but have no public plan
summary. A failed context-report write stops new inference; if assembly also
failed, its original classified failure reason is preserved.

Migration 18 adds nullable `correction_report` with no historical backfill.
Its downgrade drops only these correction facts. Retain the database and use
the [pending-operation policy guards](#upgrading-pending-operations) when
rolling back; raw, canonical Markdown and authenticated stages are preserved.

## MCP contract

MCP is the primary agent-facing interface.

The running service exposes MCP Streamable HTTP on its existing listener at
`http://127.0.0.1:8080/mcp`.

MCP authentication follows `knowl.mcp.auth_mode`. Token mode requires the
operator bearer in the HTTP `Authorization` header; public mode does not.

The read-only default exposes exactly:

- `knowl_retrieve`
- `knowl_page`
- `knowl_operation`

Explicit token-authenticated `access_mode: read_write` additionally exposes
`knowl_ingest`. See [HTTP facade access control](access-control.md) for native
tool omission and gateway call-denial behavior.

### MCP usage skill

Knowl publishes one server-authored usage skill for agents that support the MCP
Skills Extension. The server advertises `io.modelcontextprotocol/skills` and
serves `skill://knowl/SKILL.md`; compatible hosts can discover its manifest with
`skills/list`, refresh it with `skills/get`, and load the Markdown through
`resources/read`. Hosts still decide whether to load it, label its server
origin, verify its digest, and obtain any required approval. The skill is
instructional content, not authorization.

Read-only and read-write servers expose the same skill manifest and bytes. Its
ingest workflow is conditional on `knowl_ingest` being present in ordinary
`tools/list` discovery. Loading the skill cannot add that tool or bypass the
configured MCP authentication, access mode, or scope. Clients that do not
support the Skills Extension continue to use the existing MCP tools unchanged.
MCP discovery reads the server resource; it does not install files on the host.

The sole authored source is
[`internal/mcpsdk/skills/knowl/SKILL.md`](../internal/mcpsdk/skills/knowl/SKILL.md).
The release binary embeds those exact bytes. Root
[`skills.sh.json`](../skills.sh.json) also makes the same directory discoverable
to compatible Git skill installers:

```bash
npx skills add baldaworks/knowl --skill knowl
```

For reproducible installation before a release containing this skill is
published, pin the full 40-character commit SHA of a commit that contains the
canonical skill:

```bash
npx skills add baldaworks/knowl@<full-40-character-commit-sha> --skill knowl
```

After a release tag containing the skill is published, that tag can be used in
place of the commit SHA. Do not assume that an older published tag includes it.

If an installer does not read `skills.sh.json` but accepts GitHub tree URLs,
use the canonical directory directly:

```bash
npx skills add https://github.com/baldaworks/knowl/tree/<tag-containing-the-skill-or-full-40-character-commit-sha>/internal/mcpsdk/skills/knowl
```

Installing the Git skill neither installs nor configures the Knowl MCP server
and does not grant credentials; configure the MCP connection separately.

This usage skill is distinct from the local Codex plugin's `$knowl:setup` and
`$knowl:run` workflow skills. Those release-pinned workflows configure and run
project-local Knowl maintenance; they are not copies or alternate delivery
paths for the MCP usage skill. See the [Codex plugin guide](local-codex.md).

MCP and HTTP call the same underlying application services.

Use `knowl_retrieve` to discover a page ID, then call `knowl_page` with that
`page_id` and the same optional `scope` to read the complete page and its direct
links. Both tools return their typed result once in structured content; text
content is only a short untrusted-content notice and does not duplicate snippets
or Markdown. Invalid IDs, missing pages, oversized results and unavailable
workspaces use stable `invalid_arguments`, `not_found`,
`read_limit_exceeded` and `service_unavailable` tool errors.

Example `knowl_page` arguments (`scope` is optional):

```json
{
  "page_id": "concepts/badger",
  "scope": "default"
}
```

For `knowl_ingest`, pass a URI reference as tool arguments:

```json
{
  "uri": "https://example.com/adr/session-memory-store"
}
```

To ingest the document's contents, pass its already obtained text instead:

```json
{
  "content": "# Session storage\n\nSessions use Badger for local persistence.",
  "media_type": "text/markdown",
  "origin": "https://example.com/adr/session-memory-store",
  "idempotency_key": "adr-session-store-v1"
}
```

The same exactly-one-payload and no-download rules apply. Poll
`knowl_operation` with the returned `operation_id`:

```json
{
  "id": "op_01K..."
}
```

## Lifecycle and readiness

Host construction performs:

1. workspace validation;
2. selected-store setup/migration;
3. recovery;
4. projection preparation;
5. listener startup.

`/healthz` only means the process is serving HTTP.

`/readyz` means:

- workspace is usable;
- store is open;
- recovery completed;
- projections are ready for retrieve/operation reads.

## Sidecar notes

The [service deployment assets](service.md) assume:

- Knowl owns `/var/lib/knowl`;
- the canonical workspace is `/var/lib/knowl/knowledge`;
- the agent talks to Knowl over MCP or the same KISS HTTP contract;
- the agent does not mutate `raw/`, `wiki/`, or `.knowl/` directly.

<a id="fx-embedding"></a>

## Go application integration

For Go applications:

- root `pkg/knowl` is the non-Fx runtime entrypoint;
- `pkg/knowlfx.NewApp` wraps the same runtime with Fx lifecycle management.

Both entrypoints use the same application services and storage contracts.
