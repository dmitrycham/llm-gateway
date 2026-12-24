# ADR-007: Hybrid search (FTS + vector, RRF) in Phase 1

- Status: Accepted
- Date: 2026-11-24

## Context

The RAG service must find the right fragments for a question within one workspace.
Vector search finds fragments with similar meaning, but it is weak on exact tokens:
product codes, article numbers, names, error codes and rare terms. These are common
in the questions that site visitors ask. Full-text search (FTS) is strong on exact
words and weak on paraphrases.

The evals (spec §14.2) measure Recall on a fixed set of questions. One missed
fragment changes Recall by about 3 percentage points, so retrieval quality is visible
in the results.

All data is in PostgreSQL already (pgvector for embeddings, ADR-002 for the queue).

## Decision

Retrieval in Phase 1 is hybrid: a vector channel and an FTS channel, merged with
Reciprocal Rank Fusion (RRF).

- **Vector channel.** pgvector, cosine distance, `top_k = 20`. The `embedding` column
  has no fixed dimension; each embedding profile has its own partial HNSW index on
  `embedding::vector(N)`. The query uses the same cast and a literal `profile_id` from
  trusted configuration, so the planner uses the partial index. Iterative index scans
  (pgvector ≥ 0.8, `hnsw.iterative_scan = relaxed_order`) keep small workspaces from
  losing rows to the post-index filter. With `relaxed_order`, pgvector may return
  candidates slightly out of distance order, so the order of the index output is not
  a rank. The query first materializes the candidates, then computes the rank as
  `row_number() OVER (ORDER BY distance + 0, chunk_id)`, and only this rank goes into
  RRF (`+ 0` keeps the planner from using the index order again; `chunk_id` breaks
  ties). Exact search without an index is allowed for small data; the mode
  (`exact` / `ann`) is a profile setting.
- **FTS channel.** `ai.chunks.tsv` is a generated column
  `to_tsvector(fts_config, content)` with a GIN index. The query uses
  `websearch_to_tsquery`, ranking uses `ts_rank_cd`, `top_k = 20`.
  `fts_config` comes from the document settings (default `russian`).
  - **Only codes are searched**, not the whole question. A code is a word with a digit
    that also has a letter or an inner `-`, `_`, `.`, `/` or `:`, or that has at least
    four characters: `D-17`, `40-1187`, `v1.2` and `2026`, but not `60` or `£75`. When a
    code has `/` or `:` inside, the parts between these signs that are codes themselves
    are searched too: `P-409/P-410` also as `P-409` and as `P-410`, and `error:P-409` also
    as `P-409`. `24/7`, `12:30` and `10/24` stay one code. A question without a code uses
    the vector channel alone. In a trial (LGW-86), Recall@5 / @10 of the 33 cases of the
    evaluation set stayed at 0.864 / 0.939, the values of the vector channel. For all of 84
    questions about the 28 codes of the documents, the chunk was in the first six; with the
    vector channel alone, for 50.
  - **The query** has each code in quotes and `or` between them: `"D-17" or "P-409"`. The
    quotes make a phrase, and the function never raises a syntax error. The query is built
    once for each language configuration, and each chunk is searched with the one that made
    its `tsv`.
  - **Words joined with `/` or `:` in a chunk.** The parser of PostgreSQL can make one token
    of them, so `tsv` can miss a code, such as the second one of `P-409/P-410`. When a chunk
    has a joined word and a number of the codes, the query parses its text again, with spaces
    instead of these signs. The query text gets the same spaces. All other chunks use `tsv`.
    A search that uses the GIN index needs these spaces in `tsv` itself, so a migration.
  - **The GIN index is not used** while the search is exact. `@@` is not leakproof, so
    under RLS (ADR-008) PostgreSQL checks the policy of a row first. The query reads the
    chunks of the workspace, as the exact vector search does (about 2 ms for 5000 chunks
    in the trial). The index stays.
- **Both channels** filter by `workspace_id`, the active embedding profile and the
  active versions of documents that are not deleted.
- **Fusion.** Score of a fragment = `Σ 1 / (k + rank_i)` over both channels, `k = 60`.
  The best `context_top_n = 6` fragments go into the context, if they pass the
  profile's relevance threshold in the vector channel or have a non-zero FTS rank.
- The relevance threshold is set **per embedding profile**, because distance scales
  differ between models.

Default values live in spec §10.

## Consequences

Trade-off: better Recall on exact codes and numbers, in exchange for a second index, a
second query for a question with a code and more tuning parameters.

Positive:

- Questions with exact identifiers find their fragments even when embeddings miss them.
- RRF uses ranks, not raw scores, so the two channels need no score calibration.
- Everything runs in one PostgreSQL query plan per channel, inside one transaction with
  the RLS setting (ADR-008). No extra service.

Negative:

- More storage and write work: a GIN index on `tsv` next to the HNSW indexes.
- Two queries per question add latency (milliseconds; small next to model latency).
- The vector rank must be computed after a re-sort (see Decision). A test with
  out-of-order candidates checks that a closer fragment always gets the better rank.
- More parameters to tune: `top_k` of each channel, `k`, `context_top_n`, thresholds.
  They are fixed before an eval run and not changed during it.
- FTS quality depends on the language configuration. Mixed-language documents need a
  sensible `fts_config` choice.
- Names and rare words without a digit depend on the vector channel: they do not go to
  the FTS channel.

## Alternatives considered

- **Vector search only (rejected).** Simpler, but it misses exact identifiers, which
  are a large part of real support questions.
- **All words of the question in the FTS channel (rejected).** This was the first version
  of this decision. In the trial, a query that needs all words (AND) matched a chunk for
  only 4 of the 33 cases, and it found the chunk for 68 of the 84 code questions. A query
  for any word (OR) found it for 81. Its Recall@5 / @10 was 0.879 / 0.909: four cases were
  better and three were worse, which is chance. Searching only the codes fixes what the
  vector channel cannot do, and changes nothing else.
- **Weighted sum of normalized scores (rejected).** Needs per-model score
  normalization and weights that drift when the embedding profile changes. RRF is
  stable without calibration.
- **External search engine such as OpenSearch (rejected).** Strong FTS, but a second
  data store to sync, secure and back up. PostgreSQL FTS is enough at this scale.
- **Cross-encoder reranker in Phase 1 (rejected for now).** It may improve precision,
  but it adds a model call per question. It can be added later if the evals show the
  need.
