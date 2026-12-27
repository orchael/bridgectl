# Local telemetry history analysis

This pipeline reads only one explicitly supplied Bridge organization prefix. It writes raw caches, a compact SQLite index, and derived datasets to a restricted directory outside Git. Do not copy that directory into a repository or upload it to another service.

## Weekly run

For a single production organization the original command below remains valid. Add `--site bridge.orchael.com` explicitly if desired. Each site and organization must use its own data directory; the manifest rejects a scope change in an existing cache.

Set `ORG_ID` to the authorized Bridge organization UUID, `AWS_PROFILE` to the existing authorized AWS profile, and `DATA_DIR` to a durable private directory outside every Git checkout. Keep it mode `0700`. Prefer `${XDG_DATA_HOME:-$HOME/.local/share}/bridgectl/ballast-telemetry-<private-run-name>`. Retention cleanup considers only immediate child directories whose names begin with `ballast-telemetry-`. A cache migrated from a temporary directory retains its manifest, objects, and SQLite checkpoint without re-downloading. Set a fixed UTC window so comparisons can be reproduced. Keep the private reports, review dataset, and database in this directory; do not commit or upload them.

```sh
set -e
python3 -B scripts/telemetry_history.py weekly \
  --organization-id "$ORG_ID" --profile "$AWS_PROFILE" --data-dir "$DATA_DIR" \
  --since "$SINCE_UTC" --until "$UNTIL_UTC" \
  --all-objects \
  --bridge-checker /path/to/bridge/scripts/telemetry_completeness.py
python3 -B scripts/telemetry_questions.py --data-dir "$DATA_DIR"
python3 -B scripts/telemetry_github.py --data-dir "$DATA_DIR" \
  --max-remote-commits 300 --max-remote-prs 100
python3 -B scripts/telemetry_github_outcomes.py --data-dir "$DATA_DIR"
python3 -B scripts/telemetry_reports.py --data-dir "$DATA_DIR"
python3 -B scripts/telemetry_cache.py --base-dir "${XDG_DATA_HOME:-$HOME/.local/share}/bridgectl" \
  --current-data-dir "$DATA_DIR" --retain-days 90
```

The full metadata scan paginates `ListObjectsV2` and stores a continuation token after each page. An interrupted listing resumes from that token. The scoped cache reuses immutable objects, resumes interrupted individual downloads with range requests, and validates the S3 ETag or checksum. Gzip JSON and legacy JSON are accepted. `--bulk-sync` is only an optional first-cache accelerator; omit it on weekly runs. A weekly run lists the full authorized prefix again to discover delayed uploads. The SQLite event index adds new immutable objects incrementally; fragmented events can require a full cached fragment scan. It rebuilds selected session summaries from the cached archive because object keys do not contain session IDs.

The event window is based on `occurred_at`; S3 modification time is kept separately in the manifest. Selection includes all events from sessions that intersect the window, so a selected session can begin earlier. Complete sessions require all segments from the authorized organization archive, not only objects uploaded during the window. Completeness uses composite organization/source/session identity and cumulative checkpoints. A missing archive segment or broken fragment invalidates the completeness claim. The optional `--bridge-checker PATH` applies Bridge's existing completeness summarizer one session at a time, keeping memory bounded.

The JSONL datasets are readable directly with DuckDB's `read_ndjson_auto` for ad hoc local queries. DuckDB and Parquet are optional: the default SQLite plus JSONL path adds no new dependency, while a private Parquet conversion may improve repeated scans and compression. Keep all derivatives in the same restricted directory. Question classes and command hints are heuristic; they are not structured permission grants or tool executions. GitHub enrichment verifies commit and PR identifiers through the existing `gh` authentication and never sends raw conversation text.

`telemetry_questions.py` writes versioned, provenance-linked logical questions and redraw observations separately from immutable events. To create a private stratified human-review batch, run `python3 -B scripts/telemetry_evaluation.py sample --data-dir "$DATA_DIR"` once. Review `classifier-review/README.md` locally, save human labels as `classifier-review/labels.jsonl`, then run `python3 -B scripts/telemetry_evaluation.py score --data-dir "$DATA_DIR"`. The labels are required before classifier precision or recall can be claimed. Scores are unweighted sample results; production-wide rates require validated observation-unit linkage and population weighting. Every analysis stage records the manifest generation and event window; the Go report has a separate checksum-bearing stage record. `telemetry_reports.py` refuses stale or mismatched stages and writes an analysis-complete marker only after reports finish for a fully cached manifest. `telemetry_cache.py` lists old runs only when the marker matches the latest manifest generation and no partial files remain; `--apply` explicitly deletes eligible runs after review. It protects the current run and any ancestor containing it.

Run focused checks with `PYTHONDONTWRITEBYTECODE=1 python3 -B -m unittest discover -s scripts -p 'test_telemetry_*.py' -v` and `go test ./internal/telemetry ./cmd/telemetry-history-report`.

Classifier review batches and scores record the manifest generation, event window, analyzer version, and sample hash. Reports exclude scores from a different cohort. Missing normalized datasets cause report generation to fail; a legitimate empty dataset must exist as an empty JSONL file.

An older SQLite index without `indexed_objects` cannot prove which object keys it consumed. The pipeline refuses to resume that index, even if its event and object counts match the current manifest. Preserve the old cache and rebuild the index from its cached objects in a separate private run directory. Keep the original until the new run passes completeness and report checks.

GitHub association output is replaced atomically. Its SHA-256 checksum binds enrichment, outcome metadata, and final reports. An interrupted enrichment removes completion markers, so reports cannot certify a partial association dataset.

## Production, development, or both

`telemetry_weekly.py` uses the same event window and analysis stages for either site. It discovers development organization directories only beneath `bridge.orchael.dev/`, and only when `--all-development-organizations` is supplied after explicit authorization. It never lists another site or writes to S3. Each development organization has a private manifest, immutable object cache, SQLite index, and reports under `$DATA_ROOT/development/<organization-id>/`. Existing production objects are reused under `$PROD_DATA_DIR`. New immutable uploads are downloaded incrementally; the full scoped metadata listing is repeated to detect late uploads. The combined report sums aggregate counts and does not merge raw tenant records.

```sh
python3 -B scripts/telemetry_weekly.py --environment both \
  --production-organization-id "$PROD_ORG_ID" \
  --production-data-dir "$PROD_DATA_DIR" \
  --all-development-organizations --data-root "$DATA_ROOT" \
  --profile "$AWS_PROFILE" --since "$SINCE_UTC" --until "$UNTIL_UTC" \
  --bridge-checker /path/to/bridge/scripts/telemetry_completeness.py
```

For production only, set `--environment production` and omit `--all-development-organizations`. For development only, set `--environment development` and omit the two production arguments. `$DATA_ROOT/reports/` contains private production, development, and combined aggregate reports when both sites are selected. The collector-version comparison counts archived objects, while session and event metrics use the selected event window. Development does not imply that every session is a synthetic test; the current archive has no verified session-purpose field, so development sessions are excluded from normal engineering effectiveness claims.

## Human classifier review

The sample and every excerpt remain in each private data directory. Review production and active development samples separately in a local terminal. This command saves one human label at a time and resumes from the existing `labels.jsonl` file:

```sh
python3 -B scripts/telemetry_label.py --data-dir "$SCOPE_DATA_DIR" --status
python3 -B scripts/telemetry_label.py --data-dir "$SCOPE_DATA_DIR" --reviewer "$REVIEWER"
python3 -B scripts/telemetry_evaluation.py score --data-dir "$SCOPE_DATA_DIR"
```

For each item, decide whether it is a genuine request for human input, its class, whether a displayed repeat is a redraw or a new request, whether an answer matches the related question, and whether a permission decision is visible. Use `?` when evidence is insufficient and `q` to save and exit. The interactive command refuses redirected input or output so excerpts do not enter CI logs. Do not send excerpts to an LLM without a separately authorized data-handling policy. LLM suggestions are never ground truth for `score`. When a later weekly window creates a new sample, archive any completed labels privately before resampling; reports exclude labels from a different sample or window.
