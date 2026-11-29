# Automatic hybrid indexing of a growing tourism wiki

The Linux integration scenario runs a long-lived Knowl host on SQLite or
PostgreSQL. It grows a synthetic tourism wiki in four commits, then uses the
MCP SDK to submit and revise another fact. All query and passage vectors come
from the configured multilingual E5 endpoint. The deterministic maintenance
fixture writes the supplied fact into a canonical OKF page.

## Corpus and retrieval

The bulk fixture writes 12 sections per page. Most pages describe walking
trails. A harbor guide places its sailing signal in the final section. The
query asks how a boatman signals permission for the last vessel to depart
after sunset. Verification requires the original words “three amber lamps”
and the supporting reference `fixture:crossing@1` in the same evidence card.
Each growth step enters the ordinary post-commit `SearchIndex.Project` port
with its new canonical snapshot. The host remains running and keeps the same
embedding settings across all four steps.

At the largest size the separate MCP mutation submits a sailing rule, polls
the durable maintenance operation, then asks in English and Russian. The
answer changes from “violet beacon” to “turquoise beacon”. Each answer must
cite the corresponding accepted revision. The English question also matches
the page title lexically. Earlier code substituted a walking-trail excerpt
near the start of this page despite selecting its sailing section semantically.
Both SQL stores now return the winning original passage. For deletion, the
fixture removes the canonical file and calls the projection port used after
page retirement. Both queries must then return hybrid evidence without the
removed page.

The 16, 800, 1,850 and 2,210 page stages represent 192, 9,600, 22,200 and
26,520 passages. They isolate the former 8,192-chunk ceiling, the 64 MiB
logical vector ceiling and the 1 MiB serialized coverage ceiling in successive
publications. Long legal page identities make the last threshold testable
without increasing the other configuration bounds. Coverage bytes are the
size of the previous JSON encoding, calculated from actual indexed page IDs,
digests, ordinal counts and punctuation.

## Measurement method

The measured service uses the pinned ONNX weights and tokenizer for
`intfloat/multilingual-e5-base`, revision
`d128750597153bb5987e10b1c3493a34e5a4502a`, with attention-mask mean
pooling and L2 normalization to 768 float32 dimensions. The loopback
OpenAI-compatible inference fixture ran ONNX Runtime on four logical CPU
threads. Both hosts shared this service and generated their own passage
vectors. PostgreSQL used a disposable PostgreSQL 17 instance with pgvector
0.8.7. SQLite used the repository's bundled native vector support.

The lexical baseline includes reading the canonical snapshot and rebuilding
a separate lexical-only database. Commit timing covers writing the lexical
projection and desired dense revisions in the hybrid database. Dense timing
starts after commit returns and ends when the worker publishes the current
generation. Query time includes query inference and exact in-database scoring.

The harness samples Go heap and host RSS every 10 ms. These are process
observations, including the runtime and store, and may miss brief peaks.
Embedding-service memory and PostgreSQL-server memory are separate. The isolated E5 process reached a Linux RSS high-water mark of about 2.09 GiB during the run.
SQLite temporary-file observations sample live file descriptors. The PostgreSQL
temporary-byte counter is cumulative for the isolated database and may lag a query until PostgreSQL flushes statistics. A single query
timing at each publication measures that run's latency, without estimating a
latency distribution.

## Recorded publications

| Store | Pages | Chunks | Prior manifest (KiB) | Vectors (MiB) | Database (MiB) | Canonical + lexical (s) | Commit (s) | Dense worker (s) | MCP query (ms) | Rare card rank |
| --- | ---: | ---: | ---: | ---: | ---: | ---: | ---: | ---: | ---: | ---: |
| SQLite | 16 | 192 | 7.5 | 0.6 | 3.3 | 0.04 | 0.02 | 12.8 | 121 | 1 |
| SQLite | 800 | 9,600 | 393.4 | 28.1 | 71.0 | 0.53 | 0.57 | 751.4 | 728 | 1 |
| SQLite | 1,850 | 22,200 | 910.2 | 65.0 | 207.1 | 1.06 | 1.29 | 1301.3 | 851 | 1 |
| SQLite | 2,210 | 26,520 | 1087.4 | 77.7 | 210.6 | 1.41 | 1.02 | 197.9 | 926 | 1 |
| PostgreSQL | 16 | 192 | 7.5 | 0.6 | 10.2 | 0.02 | 0.03 | 12.6 | 346 | 1 |
| PostgreSQL | 800 | 9,600 | 393.4 | 28.1 | 83.2 | 0.61 | 1.25 | 751.4 | 390 | 1 |
| PostgreSQL | 1,850 | 22,200 | 910.2 | 65.0 | 247.5 | 0.99 | 1.66 | 1300.7 | 367 | 1 |
| PostgreSQL | 2,210 | 26,520 | 1087.4 | 77.7 | 282.0 | 1.25 | 1.66 | 197.4 | 443 | 1 |

## Host memory

| Store | Pages | Lexical peak heap (MiB) | Dense peak heap (MiB) | Lexical peak RSS (MiB) | Dense peak RSS (MiB) | Dense RSS change (MiB) |
| --- | ---: | ---: | ---: | ---: | ---: | ---: |
| SQLite | 16 | 24.1 | 5.2 | 50.3 | 51.0 | 4.6 |
| SQLite | 800 | 16.0 | 11.4 | 72.5 | 68.4 | 0.0 |
| SQLite | 1,850 | 29.8 | 18.4 | 103.6 | 123.1 | 0.0 |
| SQLite | 2,210 | 35.0 | 19.0 | 113.4 | 107.2 | 0.0 |
| PostgreSQL | 16 | 28.7 | 6.6 | 47.9 | 48.2 | 0.0 |
| PostgreSQL | 800 | 17.0 | 12.9 | 64.5 | 55.7 | 0.0 |
| PostgreSQL | 1,850 | 27.9 | 21.3 | 87.7 | 82.1 | 0.0 |
| PostgreSQL | 2,210 | 30.5 | 20.2 | 93.2 | 88.1 | 0.0 |

The final SQLite query reached 53,477,011 bytes in sampled open temporary files. PostgreSQL's database counter rose from 48,590,576 to 90,212,512 bytes (41,621,936 bytes across three additional files). Exact ranking still consumes database work space as the corpus grows.

## Canonical commit working set

A separate run sampled the foreground target transaction at the same four sizes with the background worker deferred. The control rebuilds the lexical-only database. The entries below are peak host-process values during each interval.

| Store | Pages | Lexical heap (MiB) | Target commit heap (MiB) | Lexical RSS (MiB) | Target commit RSS (MiB) |
| --- | ---: | ---: | ---: | ---: | ---: |
| SQLite | 16 | 24.1 | 2.9 | 43.9 | 44.4 |
| SQLite | 800 | 16.1 | 16.4 | 66.5 | 71.8 |
| SQLite | 1,850 | 27.9 | 34.1 | 98.7 | 99.5 |
| SQLite | 2,210 | 35.8 | 44.8 | 108.3 | 122.8 |
| PostgreSQL | 16 | 20.9 | 3.8 | 41.6 | 41.7 |
| PostgreSQL | 800 | 15.2 | 19.6 | 62.1 | 63.3 |
| PostgreSQL | 1,850 | 30.1 | 37.6 | 85.2 | 85.4 |
| PostgreSQL | 2,210 | 35.2 | 39.4 | 90.1 | 90.1 |

Both stores published the final 360 new pages in about 198 seconds and returned
the sailing rule first in every measured query. At the final publication its
winning passage was ordinal 11. Native cosine similarity was 0.828031853 on
SQLite and 0.828031589 on PostgreSQL. Both hosts then passed MCP ingest,
amendment, English and Russian retrieval and canonical removal. The final
26,520 chunks held 81,469,440 logical vector bytes. Their old manifest would
have required 1,113,460 bytes.

The recorded fixture added catalog links during the 1,850-page stage. This
changed the context of the first 800 pages, so the worker re-embedded them.
The checked-in harness creates reachable catalogs from the first stage.
The final append preserved all 1,850 previous revisions in the measured run.

## Reproduce

Point `KNOWL_GROWTH_E5_ENDPOINT` at an OpenAI-compatible endpoint serving the
pinned model. For PostgreSQL, set `KNOWL_GROWTH_PG_ADMIN_DSN` to a disposable
cluster that permits creation of staging databases and has pgvector available.
The optional `KNOWL_GROWTH_ARTIFACT_DIR` retains the generated workspace and
JSONL measurements for inspection.

```sh
KNOWL_GROWTH_BACKEND=sqlite go test -tags integration ./pkg/knowl -run '^TestDenseGrowthE5$' -count=1 -timeout=3h -v
KNOWL_GROWTH_BACKEND=postgres go test -tags integration ./pkg/knowl -run '^TestDenseGrowthE5$' -count=1 -timeout=3h -v
```
