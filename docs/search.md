# Search your wiki

Knowl uses lexical search by default. It matches indexed page text, titles,
headings and tags. With embeddings enabled, hybrid search combines lexical and
semantic candidates and returns evidence from the same published wiki. An
embedding model helps match related wording; it does not generate answers or
maintain pages.

Semantic page scoring executes exhaustively inside the database: bundled
CGO-free sqlite-vec for SQLite, or operator-provisioned pgvector for PostgreSQL.
Each eligible page receives its maximum **native true cosine** across every
query window and chunk before the page candidate limit is applied. Equal native
scores use the lowest winning chunk ordinal, then bytewise page identity;
close unequal scores keep native database order, without an ordering epsilon.
This can change page order or evidence from the old near-unit Go dot product,
and between backends. Lexical ordering and bounded fusion remain unchanged.

Knowl publishes a scope only when every page revision for the current lexical
snapshot and model space is complete. Searches pin that publication in one
database read transaction. The database scores the eligible vectors and Knowl
validates each winning passage against its canonical page. When both channels match a page, its evidence card uses the original winning semantic passage. The ordinary read
path transfers only candidates and their source evidence. An explicit rebuild
also audits stored vectors and repairs damaged revisions.
[Native search measurements](testing/native-vectors.md) describe the exact
scoring implementation.

Search configuration is independent of how you run Knowl: project-local CLI,
MCP/HTTP service and Go applications share the same retrieval behavior. The
wiki maintainer remains your separately configured [agent](agents.md).

Choose an external OpenAI-compatible embedding API or a [local TEI server](#local-embedding-server).
For an external API, replace the example endpoint, model, revision, dimensions
and prefixes with the values required by that deployment. For local TEI, use
the pinned reference configuration below. See [measurements](testing.md#real-cpu-embedding-quality-gate)
for evaluated quality and resource use.

## Wiki location in page embeddings

Indexing prepends canonical wiki-location context to the existing page inputs:
wiki catalog titles, page metadata, local heading ancestry, then source text.
Membership follows links in `index.md` catalogs, not filesystem directories.
The root catalog title is included; shared pages include every distinct semantic
placement in stable order. Legacy pages without a placement have no wiki-path
prefix. Queries still use the same hybrid retrieval pipeline and query embedding;
there is no catalog-routing model call or additional vector index.

Catalog titles are indexing context, not source evidence. Returned snippets still
come from the original page. Renaming or moving a catalog changes the inputs of
its affected pages even when those page bytes do not change. Normal publication
recomputes those vectors and reuses unchanged authenticated inputs; explicit
rebuild audits matching revisions before reuse. Reordering catalog links does not change the
semantic input. SQLite and PostgreSQL persist the path context with the page so
evidence validation and reuse reconstruct the same input that was embedded.

Knowl reserves space for body text in every passage. If the full path, title,
metadata and heading context is too long, the encoder prioritizes the title and
nearest heading. Body passages continue to the end of the page, retaining their
original byte offsets for citation. Invalid path references remain visible in
workspace validation. A change to the encoder version creates a new model space.

## Configure an embedding API

Embeddings are off by default. Disabled configuration creates no embedding
client, reads no embedding credential and makes no model/readiness request.
The maintainer selected by `knowl.provider` remains a separate requirement.

Merge this opt-in fragment into your existing configuration, preserving the
maintainer, sources, storage and authentication. The endpoint below addresses
the local TEI service on its private Compose network:

```yaml
knowl:
  embeddings:
    enabled: true
    endpoint: http://tei:80/v1/embeddings
    model: intfloat/multilingual-e5-base
    revision: d128750597153bb5987e10b1c3493a34e5a4502a
    dimensions: 768
    query_prefix: 'query: '
    passage_prefix: 'passage: '
    failure_policy: lexical
```

`endpoint` is the full URL for one OpenAI-compatible float embedding API. Use
`api_key_env: YOUR_EMBEDDING_KEY` to read an optional bearer credential from the
process environment. It names the variable, not its value; a missing configured
credential fails startup. Enabled configuration requires model/revision and
1–4,096 dimensions. Model/revision/prefix fields are bounded at 256 UTF-8 bytes;
the endpoint at 2,048. Empty prefixes are supported for models that require none.
Userinfo and fragments in endpoints are rejected. HTTPS uses normal TLS;
private HTTP is supported. Redirects and inference retries are disabled.

The operator must keep the declared immutable revision aligned with the served
weights. The response model name and vector dimension are checked; the generic
API cannot attest weight identity. Change the declared revision and rebuild
when weights change. The pinned reference is
[E5-base](https://huggingface.co/intfloat/multilingual-e5-base), served by the
[local TEI server](#local-embedding-server) with mean float32 output,
required prefixes and server truncation disabled.

## Coverage, limits and recovery

| Setting or fixed bound | Behavior |
| --- | --- |
| `failure_policy: lexical` | Classified embedding failure returns lexical evidence with `degraded` mode and a safe reason |
| `failure_policy: strict` | Missing/unavailable/incompatible dense retrieval returns a typed failure |
| Request | At most 16 inputs, 2,048 UTF-8 bytes each including prefix, 64 KiB serialized body |
| Response | At most 1 MiB; complete unique indices, exact model/dimensions, finite nonzero normalized vectors |
| Inference | 10-second request bound or earlier caller deadline; four concurrent client requests, no hidden retry |
| Semantic input | Markdown/OKF pages: heading sections, up to 384 runes per input, split at block boundaries; queries and source signals: up to four 384-rune windows with 64-rune overlap |
| Dense indexing | One page revision at a time, up to 16 inputs per checkpoint. The host gives each configured scope a turn. |

A scope can grow past 8,192 chunks, 64 MiB of vectors and 1 MiB of legacy
coverage metadata on the same configuration. The worker records page revisions
and their progress in the database. A checkpoint bounds inference and vector
memory independently of scope size. The canonical snapshot and lexical
projection still process the scope, and exact semantic scoring costs grow with
the eligible chunk population and query windows. Model dimensions range from
1 to 4,096. `ScannedChunks` reports the published chunk count before source
filtering. The candidate limit is `min(100,max(20,4*k))`.

Rune limits are independent of tokenizer limits. The embedding service must
reject token overflow. Classification and fallback use the same rules as
query-time inference. Bounded query and source windows report omissions.
Canonical page-size and maintenance-request validation remain in effect.

Public HTTP/MCP retrieve returns at most three ranked compact cards. Each card
contains `page_id`, title, an extractive snippet of at most 800 Unicode code
points, one optional supporting citation and `untrusted: true`; the common JSON
is limited to 8 KiB. This is only the public delivery shape: ranking and rich
operator/internal search retain their own evidence models. Read complete page
content and provenance with `GET /v1/pages/{page_id}` or `knowl_page`.

HTTP/MCP results optionally include, for example:

```json
{"retrieval":{"effective":"degraded","reason":"unavailable"}}
```

Effective modes are `lexical`, `hybrid`, `degraded`, and `failed`. Go
`QueryResult.Retrieval`, `IngestResult.Retrieval` and durable
`Operation.Retrieval` additionally carry requested mode, model-space prefix,
candidate/scanned-chunk counts and omitted coverage. Maintenance records its
selection report before maintainer inference. `Operation.RetrievalAttempt`
identifies its originating work attempt; terminal/legacy replay does not invent
or replace historical reports. Reports omit text, endpoint URLs, credentials and
upstream error bodies. Public transport exposes only effective mode and reason.

A projection refresh after source synchronization or a canonical edit updates
lexical search, links and source provenance. For Markdown and OKF pages, dense
inputs follow document sections and their heading ancestry; long sections split
at block boundaries, and an oversized block splits into bounded pieces. The
title and semantic metadata accompany the page inputs; dense citations retain
the original document text. The projection reuses a prior vector only when its
model space, complete prior state and prepared input match. An unchanged
snapshot or a source-only revision therefore needs no new page embeddings;
changed sections require new embeddings.

A canonical commit updates lexical rows and the desired dense revisions in one
transaction, then wakes the host worker. Each turn validates and checkpoints a
bounded batch. The next turn resumes that page or processes another scope.
After a page edit, hybrid retrieval continues to score unchanged pages from
the last published vector index. Updated pages are searchable lexically as
soon as their text commits. Their replacement vectors enter search together
when the next generation publishes. Deleted pages are excluded immediately.
If no published chunks remain eligible (including the initial build or a
change of embedding space), the configured failure policy applies.

If a canonical write succeeds while its SQL transaction fails, the operation
reports a projection failure. The last successful SQL snapshot can still serve
queries, including a page just removed from the workspace, until the host
automatically reconciles that scope. The atomic visibility boundary is the
successful lexical and desired-revision transaction.

The worker also polls durable targets, retries transient failures with backoff
and resumes after restart. Correcting an invalid page creates a new desired
revision. Provider inference runs outside writer transactions. Old revisions
are removed incrementally after they cease to be desired. Maintenance replay
preserves recorded decisions and never calls the model for a historical result.

Short-lived readers and explicit drains use the caller or configured rebuild
deadline. An explicit `knowl.RebuildProjection(ctx, config, snapshot)` audits
the selected snapshot and drives its target through the same bounded batches.
Changing model, revision, dimensions, prefixes or encoder identity automatically
builds a compatible projection. An unsuccessful strict operation can leave
committed canonical data pending dense repair. Check the retrieval status to
confirm that a particular query ran in hybrid mode.

Goose migration 30 adds durable targets and revisions on both stores. SQLite
also stores the new float32 chunk rows there. PostgreSQL optional migration 2
adds the native pgvector chunk table. On upgrade, a configured host derives its
desired revisions from canonical pages and starts indexing automatically.

Migration 16 originally added disposable vector state/reports, and 21 coverage.
The native transition is numbered Goose SQL migration 26 on both backends: it adds a format
marker and invalidates derived dense state, preserving canonical/raw/source and
operation data. SQLite keeps portable little-endian float32 BLOBs with the
bundled native capability, including `CGO_ENABLED=0`; no extension installation,
shared-library load path or external model process is needed for its SQL math.
Inference still uses the configured provider.

Stop old writers, start the matching binary to apply migrations automatically,
allow background indexing to finish and verify an actual hybrid retrieval.
Format/preprocessing changes require
fresh dense publication; do not treat legacy state as ready. PostgreSQL's base
stream stays extension-free and its additional optional Goose SQL migration 1 converts
derived vectors to native pgvector when embeddings are enabled. Missing required
extension capability, migration authority or valid schema stops startup even
with lexical fallback configured. See [PostgreSQL deployment and recovery](postgres.md)
for extension provisioning, runtime grants and corrupt-history recovery, and
[optional database-only Up/Down](operations.md#database-schema-migrations).
All new application schema changes are Goose SQL; automatic startup migrations
and historical Go migration 19 remain supported.
Down invalidates derived native state; pair schema and compatible binary and
rebuild before resuming. Disabling embeddings retains default lexical behavior and
ignores derived vectors. See [pending-operation recovery](operations.md#upgrading-pending-operations)
for generation changes.

## Local embedding server

Complete the [service setup](service.md#build-and-run), including its three
environment variables. From this checkout, opt in with the checked-in
[embedding config](../deploy/sidecar/embeddings.yaml) and
[Compose overlay](../deploy/sidecar/embeddings.compose.yaml):

```bash
docker compose -f deploy/sidecar/compose.yaml \
  -f deploy/sidecar/embeddings.compose.yaml up --build -d
```

The base service profile remains lexical-only. The overlay mounts
`embeddings.yaml` as a **complete replacement configuration**, preserving the
base profile's OpenAI maintainer, engineering source, storage and operator token.
It does not merge individual Knowl settings. If you customized the base config,
carry those settings into your complete hybrid config before switching profiles.
Use the current checkout; the historical v0.5.0 quickstart is a separate recipe.

The private `tei` service runs the pinned linux/amd64 CPU TEI 1.9.0 image and
E5-base revision `d128750597153bb5987e10b1c3493a34e5a4502a`, returning 768
normalized dimensions. The exact image digest is in the overlay. It publishes no
host port, uses no GPU and shares Knowl's private Compose network. Mean float32,
required query/passage prefixes, no second server prompt and disabled auto
truncation match the client contract. Other machines/profiles need their own
runtime and quality validation.

First startup explicitly downloads the model into the `tei-model-cache` named
volume. Persist that volume for offline restarts. The reference allocates 2 CPU
cores and 4 GiB to TEI with a 10-minute cold-start health allowance. Observed cold
readiness was 194.5 seconds, cached restart 6.6 seconds, model cache 1,075 MiB and
idle memory about 1.91 GiB on the recorded test machine. These are fixed-profile
measurements, not hardware minima or latency guarantees. See the
[actual quality record](testing.md#real-cpu-embedding-quality-gate).

```bash
docker compose -f deploy/sidecar/compose.yaml \
  -f deploy/sidecar/embeddings.compose.yaml ps tei
```

The example permits Knowl to start during TEI cold loading using explicit
lexical fallback. Check retrieval mode as well as `/readyz`. For
`failure_policy: strict`, wait for TEI health and model loading before starting
Knowl. After an unavailable/degraded startup, restart Knowl once TEI is healthy
to rebuild dense state; queries do not repair it automatically. Stopping the
stack with `down` preserves its named volumes.

For project-local Knowl, run TEI as a separate service and publish its port only
to host loopback, then set `knowl.embeddings.endpoint` to that host URL ending in
`/v1/embeddings`. The `tei` hostname above resolves inside the Compose network,
not from a host process. Keep the same model, revision, dimensions and prefixes
on the client and server.
