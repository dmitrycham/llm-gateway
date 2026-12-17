# ADR-016: Personal data is redacted with simple patterns before cloud providers

- Status: Accepted
- Date: 2026-12-05

## Context

The gateway sends chat messages to local models (Ollama) and, later, to a cloud model
(the Claude API, spec §2.1). Text that goes to a cloud provider leaves the deployment, and
clients often paste email addresses, phone numbers, card numbers or bank details into a
prompt without thinking about it. Spec §9.3 asks that data sent to an external provider be
a conscious choice, and ADR-003 makes the gateway the single place where the data policy is
enforced.

Spec §2.4 defers full personal-data detection: the first version uses simple patterns
only. A named-entity model or an external detection service would add a dependency, latency
and a second component to keep working for every request.

Fallback and retries (ADR-003) will make more than one provider attempt per request. If
each attempt redacted on its own, a code path that skipped it would send raw text to a
second provider.

The gateway has no cloud adapter yet. The policy must still be testable now, and it must
need no change when the cloud adapter arrives.

## Decision

- **Policy per application.** `gateway.applications.pii_mode` is `off`, `redact` or
  `block`. The default is `redact`, so an application created without a choice never sends
  detected values to a cloud provider. Operators set it with
  `gateway issue-key --pii-mode` (`make dev-key PII_MODE=...`).
- **Internal calls always redact.** The RAG service's `condense` and `generate` calls
  (`/internal/v1/chat/completions`) have no application and so no `pii_mode`. They always use
  `redact`, and the audit event records that mode. There is no `off` or `block` for them.
  Since LGW-58 their data policy (`local_only`, allowed providers) comes from
  `GATEWAY_INTERNAL_LOCAL_ONLY` and `GATEWAY_INTERNAL_ALLOWED_PROVIDERS`, one policy for every
  workspace; it decides which models they may use, and redaction still applies whenever one
  of those is cloud. A policy per workspace is out of scope.
- **Cloud routes only.** A catalog entry declares `"locality": "cloud"`; an entry without it
  is local. A request that can only reach local models gets the text unchanged in every
  mode, because nothing leaves the deployment (see "Placement" for a local model with a
  cloud fallback). The locality belongs to the entry, not to the adapter, so the mock adapter
  stands in for a cloud model in tests and in the Compose stack (`mock-cloud`).
- **What is detected.** Message `content` and `name`, with these patterns, in this order (a
  later pattern never sees text an earlier one replaced):
  1. email: `local@domain.tld`;
  2. IBAN: two letters, two check digits and 11 to 30 letters or digits, compact or in
     groups separated by single spaces, where the first group holds the country code and
     the check digits; valid only if the ISO 13616 mod-97 check gives 1;
  3. card number: 13 to 19 digits, with optional single spaces or dashes; valid only if
     the Luhn check passes;
  4. phone: a leading `+` (not right after a letter or digit, so `UTC+3` is not one) with 8
     to 15 digits, or a national number with a 3 to 5 digit area code in parentheses and
     7 to 15 digits in all (`8 (912) 345-67-89`, `(123)4567`). A bare run of digits is
     never a phone, so order numbers and dates do not match.

  Card numbers and IBANs are searched inside the whole run of number groups, at every
  group boundary, because a value often follows another number (`invoice 2026 4111 1111
  1111 1111`). Overlapping valid candidates become one placeholder: when the split between
  two numbers is unclear, both are replaced, so the error is too much redaction, never part
  of a value sent. In a run that starts with a phone (the phone pattern matches at the
  `+`), a card that starts inside the phone counts only if it ends after the phone and the
  cards found after the phone leave some of those digits unredacted. So a phone and the
  year after it do not pass as a card (`+7 912 345-67-89 2026` stays `[PHONE_1]`), a card
  after the phone is still found, and a card the phone would only cut is redacted whole
  (`+1 4111 1111 1111 1111` becomes `[CARD_1]`). After `UTC+3`, or before 16 digits in one
  group, no phone matches, and the run is checked as usual. When a card overlaps a phone
  and the rest of the phone would be too short to be found on its own, the card
  placeholder takes in the whole phone (`(495) 123-89 4111 1111 1111 1111` becomes one
  `[CARD_1]`), so no phone digits are sent; a country code before a card goes into the
  card placeholder the same way. A phone match that runs into the next number is cut to its longest valid prefix,
  never inside parentheses, and a `(` after a complete phone starts the next phone's area
  code (`+1 2125 550 (495) 123-45-67` is two phones). The scan resumes right after the
  prefix, so a second phone in a row is found too.
- **Placement.** The policy runs once per request in each chat handler: after validation,
  routing (the candidates the data policy allows) and the capability check, and before the
  budget, the deadline and any provider call. Every attempt of the request uses the
  redacted request, retries and fallbacks included; they reuse it and never re-read the
  client's messages. The policy applies, and `block` refuses, whenever any candidate left
  after the data policy and capability filters is cloud, before the first attempt, even if
  that attempt is local: otherwise a local attempt followed by a cloud fallback would send
  the client's text unchanged (LGW-58).
- **`redact`** replaces each value with a typed placeholder: `[EMAIL_1]`, `[PHONE_1]`,
  `[CARD_1]`, `[IBAN_1]`. Numbers count per type in order of appearance across the request,
  and the same value (email in lower case, digits only, IBAN without spaces) always gets the
  same placeholder, so the model still sees which mentions are the same. The answer is not
  changed back.
- **`block`** refuses a request with any detected value: `400`, type
  `invalid_request_error`, code `pii_detected`, `param: messages`, `retryable: false`, and
  `details.types` with the types found. No provider is called and no usage row is written,
  because no attempt was made.
- **Values are never kept.** Responses and logs name types and counts only. Each usage row
  stores `pii_redactions` (`jsonb`, for example `{"email": 2, "card": 1}`): NULL when the
  policy did not apply (local model, or `off`), `{}` when it applied and found nothing.
- **Unknown mode fails safe.** A cloud request whose application has a mode the code does
  not know is redacted.

## Consequences

Trade-off: a cheap, predictable check with no new dependency and no extra network hop, in
exchange for detection that misses anything outside four fixed formats.

Positive:

- A cloud provider never receives a value the patterns detect, whatever attempt sends it.
  The fault-injection tests check this for plain and stream calls, success and failure, and
  the retry and fallback tests check that every later attempt, on the same model or on the
  fallback, sends the same redacted request, also when the first model is local.
- The checks are deterministic, with no model and no network call, and their cost is
  linear in the text: every candidate has a bounded length (19 digits for a card, 34
  characters for an IBAN, 15 digits for a phone), so a 1 MB body of digit runs takes
  under a second. The policy runs before the request deadline and does not watch it, so
  this bound matters.
- The usage records show how often each application sends personal data, without storing
  it.
- The Claude adapter needs no policy code: its catalog entries declare `cloud`.

Negative, known limitations:

- Names, postal addresses, passport and tax numbers, dates of birth and free-form account
  numbers are not detected.
- Phone numbers without a leading `+` or a parenthesized area code are missed, and so are
  values written in unusual ways (an email with spaces around `@`, a lower-case IBAN, digits
  split across lines).
- A national phone with a single subscriber digit (`8 (01234) 5`) is missed: allowing it
  would also match text such as `page 1 (12345) 6`.
- When a card placeholder also covers phone digits next to it (`+1 4111 1111 1111 1111`),
  the placeholder is keyed by the whole replaced text, so the same card written alone
  elsewhere gets a different number (`[CARD_1]` and `[CARD_2]`).
- About one in ten 13 to 19 digit numbers passes the Luhn check by chance, so a long order
  or tracking number, or adjacent numbers read together, can be redacted as a card, and a
  number next to a value can be swallowed by its placeholder.
- `stop` sequences are not scanned; they are short and rarely hold personal data, and
  rewriting them would change when the answer stops.
- A redacted message `name` holds a bracketed placeholder (`[EMAIL_1]`). A provider that
  restricts `name` to `[A-Za-z0-9_-]` would reject it; the cloud adapter decides how it
  sends `name` (the Claude API has no such field) when it is built.
- Answers are not scanned. With `off`, or for a value the patterns miss, the model can
  repeat personal data it received, and the answer goes to the client (and, once
  idempotent replay exists, into the stored result) unchanged.
- Placeholders are not changed back in the answer, so the client sees `[EMAIL_1]` where the
  model repeats a value.
- Redaction changes the prompt, so a question about the value itself ("is this IBAN
  valid?") cannot be answered by a cloud model.
- Internal calls redact contact details in the source documents too, even public ones. An
  answer from a cloud model may say `[PHONE_1]` instead of the support number, and a query
  condensed by a cloud model may hold a placeholder, which search cannot match.

## Alternatives considered

- **A named-entity model or detection service (deferred).** Finds names and addresses, but
  adds a dependency, latency on every request, and false positives that are hard to
  explain. Spec §2.4 defers it; the `pii` package boundary is where it would go.
- **Redaction in each adapter (rejected).** Every new adapter and every fallback path would
  need the same call, and one missed call sends raw text to a provider.
- **Restoring the values in the answer (rejected for now).** Needs a per-request mapping
  kept until the end of the stream and a rewrite of streamed chunks, where a placeholder can
  be split across chunks. It also returns values the client already has.
- **Cloud by provider name (rejected).** A hard-coded list of cloud providers cannot be
  exercised with the mock adapter, and the first cloud adapter does not exist yet.
- **Default `off` (rejected).** Safe for compatibility, but an application created without a
  choice would send detected values to a cloud model as soon as one is configured.
