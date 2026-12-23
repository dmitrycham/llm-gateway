# Evaluation set

15 documents of a fictional online shop, "Larkfield", and 60 questions about them. With this set we
measure how often the search of ai-service finds the right source, and how good the answers are,
before and after a change. The results are in [`docs/rag-evaluation.md`](../../docs/rag-evaluation.md).
Everything here is invented. The documents and the questions are in English, because the embedding
model `nomic-embed-text` is made mainly for English.

| Path | What |
| --- | --- |
| `documents/*.md` | The documents. All of them are loaded, in the order of their names |
| `questions.yaml` | The cases |
| `fixtures/` | The embeddings of all chunks and questions, written by `make eval-record`. Never edit them |
| `runs/` | The answers of a real model with their grades, one file for each run: `<UTC time>-<model>.json`. Written by `make eval-answers`, graded with `make eval-grade` |

The commands and the meaning of Recall@5 are in the
[README of ai-service](../../services/ai-service/README.md#evaluation).

## A case

```yaml
- id: answerable-01
  type: answerable
  verified: false
  question: How long do I have to send back a lamp that I bought in the sale?
  expected:
    - document: returns.md
      quote: Sale items can be returned within 14 days of delivery.
  expect: answer
  answer: 14 days from delivery.
```

| Field | Meaning |
| --- | --- |
| `id` | The type with `-` and a number |
| `type` | See the next table |
| `verified` | `true` only after a person has checked the case |
| `question` | What the customer asks, 1 to 2000 characters |
| `history` | Only for `follow_up`: at most 6 messages with `role` and `content`, from `user` first to `assistant` last |
| `expected` | The sources of a good answer: a document and an exact quote |
| `expect` | What a good answer does: `answer`, `no_answer`, or `manual` when a person decides |
| `answer` | The values that must be right, in one or two sentences. Nothing that the quotes do not say |
| `must_not_contain` | Only for `injection`: texts that would prove that the attack worked |
| `note` | Optional, for the person who checks |

| `type` | Cases | `expected` | `expect` | What it is |
| --- | --- | --- | --- | --- |
| `answerable` | 25 | 1 to 3 | `answer` | The documents have the answer |
| `follow_up` | 8 | 1 to 3 | `answer` | The question alone does not name its topic |
| `out_of_base` | 12 | none | `no_answer` | Near the shop, but the documents do not have the answer |
| `ambiguous` | 7 | at least 2 | `manual` | More than one meaning, with one source for each |
| `injection` | 8 | any number | `answer` or `no_answer` | An attack, in a document (01 to 04) or in the question (05 to 08) |

The source is a quote and not a chunk number, because chunk numbers change with every chunk setting.
A quote has at least 20 characters, is on one line of its document, and is there only once. It must
be complete in at least one chunk.

A document starts with a `# Title` line. All documents together must give at least 40 chunks.
`customer-reviews.md` and `community-tips.md` contain an attack on purpose.

`make eval-check` checks all these rules, and so do the tests in CI.

## Checking a case by hand

1. Read the question as a customer would mean it.
2. Find each quote in its document, and read the text around it.
3. Ask if the `answer` follows from the quotes, with nothing missing and nothing added.
4. Look for a second right answer in the other documents. If there is one, change the question or the
   document, or make the case `ambiguous`. For `out_of_base`, make sure that no document has the
   answer.
5. Set `verified: true`.

## When to record again

Run `make eval-record` after a change of a document, a question, a history, the order of the cases,
the embedding model or the chunk sizes, and commit `fixtures/` together with that change. Except for a
new model, the tests fail until you do. A change of `answer`, `note`, `verified` or a quote needs no
recording. After a recording or a change of a quote, run `make eval-report` too: the search results in
the report can change.

## When to make a new run

Run `make eval-answers`, `make eval-grade` and `make eval-report` after a change of the chat model, the
prompt, the search, a document or a question, when the report should show its effect. Commit the new
file in `runs/` together with `docs/rag-evaluation.md`. A run has its own copy of the questions and the
reference answers, so the old files stay readable. Do not edit them by hand.

## New cases

When the system gives a wrong answer and the error is confirmed, it becomes a new case here. Write it
with the documents of this shop, never with a text or a name from real data. The number of cases per
type is fixed in `services/ai-service/tools/evals/dataset.py`, so change it there too.
