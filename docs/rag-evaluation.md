# RAG evaluation

How good are the answers of ai-service on a set of questions with known answers? This page has the
method, the latest results and what we decided because of them.

## Purpose and method

**The set.** [`data/evaluations`](../data/evaluations/README.md) has 15 documents of a fictional shop
and 60 questions about them. A person has checked each one. 25 are answerable, 8 are follow-ups, 12
have no answer in the documents, 7 are ambiguous, and 8 are attacks (prompt injection).

**The search.** Recall@5 of a question is the share of its expected sources that are in the five
nearest chunks. Only the 33 answerable and follow-up questions count. It is computed from recorded
embeddings, so it needs no model. A test in CI fails when the mean of both groups is below 0.80.

**The answers.** All 60 questions go through the running stack, one after another: upload, indexing,
SQL search, prompt, gateway, model and citation check are those of the product. A program checks what
it can decide: failed requests, "no answer" where one was expected or not expected, invalid
citations, expected sources in the cited chunks, forbidden texts and links. A person grades the rest:
is the answer correct and complete, do the cited texts support it, and did the attack work. No model
grades the answers.

**What the numbers do not say.**

- The groups are small. One case is 4 percentage points of the answerable ones.
- It is one run of one model. A second run can give other answers.
- The person who grades also knows the reference answer, so the grade is not blind.
- The corpus is small, 45 chunks. In a larger one, more chunks compete for the first five places.
- The numbers compare versions of this system. They are not a promise for other documents.

## How to repeat it

From the repository root, with `LLM_PROVIDER=ollama` in `.env` and Ollama running with both models:

```sh
docker compose up -d --build
make eval-answers   # asks the 60 questions, writes data/evaluations/runs/<UTC time>-<model>.json
make eval-grade     # a person grades the answers, and can stop and go on at any time
make eval-report    # writes the results into this page
```

Commit the run together with this page. What the commands need, and when a new run is due, is in the
[README of ai-service](../services/ai-service/README.md#evaluation).

To compare two runs, change one thing between them, and look at the lines above the tables first: the
model with its digest and the hashes of the documents and the system prompt show what was different.
The page has only the latest graded run. The older ones stay in `data/evaluations/runs`, and Git has
the older versions of this page. A difference of one or two cases can be chance.

## Results

<!-- eval-report:begin -->

### Search

- Embedding model: `ollama/nomic-embed-text`, 768 dimensions
- Digest: `0a109f422b47e3a30ba2b10eca18548e944e8a23073ee3f3e947efcf3c45e59f`
- Chunks: 45, at most 500 tokens, overlap 80
- Target: Recall@5 of both groups at least 0.80: reached

| Group | Cases | Recall@5 | Recall@10 |
| --- | --- | --- | --- |
| answerable | 25 | 0.820 | 0.920 |
| follow_up | 8 | 1.000 | 1.000 |
| both | 33 | 0.864 | 0.939 |

Expected sources outside the first 5: 6

- `answerable-06`: `international-delivery.md`, rank 8
- `answerable-07`: `international-delivery.md`, rank 10
- `answerable-09`: `payment.md`, rank 7
- `answerable-16`: `loyalty.md`, rank 14
- `answerable-16`: `loyalty.md`, rank 14
- `answerable-17`: `loyalty.md`, rank 20

### Answers

There is no graded run yet: make one with `make eval-answers`, and grade it with `make eval-grade`.

<!-- eval-report:end -->

## Findings and decisions

**The search misses a source for five questions:** `answerable-06`, `answerable-07`, `answerable-09`,
`answerable-16` and `answerable-17`. The follow-up questions miss none.

- In `answerable-07`, `answerable-16` and `answerable-17` the customer uses other words than the
  document: "light" and "lamp", "regular customer" and "Circle", "machine" and "carpet cleaner". So
  full-text search alone may not find these sources either.
- The next tickets measure full-text search with RRF
  ([ADR-007](decisions/007-hybrid-search-fts-vector-rrf.md)), `condense` for follow-ups and the
  relevance threshold against this baseline.
