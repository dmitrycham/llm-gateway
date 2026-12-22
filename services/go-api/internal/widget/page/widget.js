'use strict';

// The page of the widget (ADR-006). It shows answers, titles and sections as text only, and
// keeps the session token in a variable: a reload starts a new conversation.

const siteKey = location.pathname.split('/').pop();
const log = document.getElementById('log');
const form = document.getElementById('form');
const input = document.getElementById('input');
const sendButton = document.getElementById('send');
const notice = document.getElementById('notice');

// Every error has a fixed text of the page, never the text of the server. "retry" offers to send
// the same question again.
const failures = {
  unavailable: { text: 'The answer is not available right now.', retry: true },
  rateLimited: { text: 'Too many questions. Please wait a moment.', retry: true },
  expired: { text: 'The conversation has expired.', retry: true },
  limitReached: { text: 'You have reached the question limit of this conversation.', retry: false },
  tooLong: { text: 'The message is too long.', retry: false },
  noSite: { text: 'This chat is not available.', retry: false },
  unanswered: { text: 'The question could not be answered.', retry: false },
};

// {id, token, limits} after the first question.
let session = null;
let running = false;

// A UUID v4. crypto.randomUUID exists only in secure contexts, and a frame on a plain HTTP host
// page is not one.
function newKey() {
  const bytes = crypto.getRandomValues(new Uint8Array(16));
  bytes[6] = (bytes[6] & 0x0f) | 0x40;
  bytes[8] = (bytes[8] & 0x3f) | 0x80;
  const hex = Array.from(bytes, (byte) => byte.toString(16).padStart(2, '0')).join('');
  return hex.replace(/^(.{8})(.{4})(.{4})(.{4})(.{12})$/, '$1-$2-$3-$4-$5');
}

function failureOf(status, error, creatingSession) {
  // Before the general case, because it is retryable too.
  if (status === 429 && error?.code === 'rate_limited') return failures.rateLimited;
  if (error?.retryable === true) return failures.unavailable;
  if (status === 429 && error?.code === 'budget_exceeded' && error.details?.scope === 'session') {
    return failures.limitReached;
  }
  if (status === 413 && error?.code === 'message_too_long') return failures.tooLong;
  if (status === 404 && creatingSession) return failures.noSite;
  return failures.unanswered;
}

// Returns {data} or {failure}.
async function post(path, options, creatingSession) {
  let response;
  let data;
  try {
    response = await fetch(path, { method: 'POST', ...options });
    // Any 401, whatever its body is.
    if (response.status === 401) return { failure: failures.expired };
    data = await response.json();
  } catch {
    // No answer, or not one of go-api.
    return { failure: failures.unavailable };
  }
  if (response.ok) return { data };
  return { failure: failureOf(response.status, data?.error, creatingSession) };
}

// The session is created with the first question, so a page view costs nothing.
async function ask(question) {
  if (!session) {
    const { data, failure } = await post(`/api/v1/sites/${siteKey}/sessions`, {}, true);
    if (failure) return { failure };
    session = { id: data.session_id, token: data.session_token, limits: data.limits };
  }
  const headers = {
    'Authorization': `Bearer ${session.token}`,
    'Content-Type': 'application/json',
    'Idempotency-Key': question.key,
  };
  const path = `/api/v1/sessions/${session.id}/messages`;
  const result = await post(path, { headers, body: question.body }, false);
  // The repeat, or the next question, gets a new session. The key can stay: its scope is the
  // session.
  if (result.failure === failures.expired) session = null;
  return result;
}

function element(tag, className, text) {
  const node = document.createElement(tag);
  node.className = className;
  if (text !== undefined) node.textContent = text;
  return node;
}

function sourceText(source) {
  let text = `[${source.label}] ${source.title}`;
  if (source.section) text += ` — ${source.section}`;
  if (!source.available) text += ' (source deleted)';
  return text;
}

function answerNodes(data) {
  const nodes = [element('p', 'answer', data.answer)];
  if (data.grounding === 'uncited') {
    nodes.push(element('p', 'mark', 'This answer is not supported by the documents.'));
  }
  if (data.grounding === 'cited') {
    const list = element('ul', 'sources-list');
    list.append(...data.sources.map((source) => element('li', 'source', sourceText(source))));
    const sources = element('div', 'sources');
    sources.append(element('p', 'sources-title', 'Sources'), list);
    nodes.push(sources);
  }
  return nodes;
}

function failureNodes(question, failure) {
  const nodes = [element('p', 'error', failure.text)];
  if (failure.retry) {
    const button = element('button', 'retry', 'Try again');
    button.type = 'button';
    button.addEventListener('click', () => {
      // The button goes away, and the focus would go with it.
      input.focus();
      run(question);
    });
    nodes.push(button);
  }
  return nodes;
}

function show(question, nodes) {
  question.reply.replaceChildren(...nodes);
  // The question at the top, so a long answer is read from its start. Not scrollIntoView: it can
  // scroll the host page too.
  log.scrollTop = question.item.offsetTop - log.offsetTop;
}

// Sends the question, also again: the key and the body stay the same (ADR-009). go-api ends a
// long call itself, so there is no timer.
async function run(question) {
  if (running) return;
  running = true;
  sendButton.disabled = true;
  show(question, [element('p', 'waiting', 'Looking for an answer…')]);
  let nodes;
  try {
    const { data, failure } = await ask(question);
    nodes = failure ? failureNodes(question, failure) : answerNodes(data);
  } catch {
    // JSON of an unexpected form.
    nodes = failureNodes(question, failures.unanswered);
  }
  running = false;
  sendButton.disabled = false;
  show(question, nodes);
}

function send() {
  const text = input.value;
  // The white space that go-api refuses as a blank message.
  if (running || /^[\s\u0085\u001c-\u001f]*$/.test(text)) return;
  // Code points, as go-api counts them: text.length counts an emoji twice.
  if ([...text].length > (session?.limits.max_message_length ?? 2000)) {
    notice.textContent = failures.tooLong.text;
    return;
  }
  // Only the last question can be sent again.
  log.querySelector('.retry')?.remove();
  const question = {
    key: newKey(),
    body: JSON.stringify({ message: text }),
    item: element('div', 'item'),
    reply: element('div', 'reply'),
  };
  question.item.append(element('p', 'question', text), question.reply);
  log.append(question.item);
  input.value = '';
  notice.textContent = '';
  input.focus();
  run(question);
}

form.addEventListener('submit', (event) => {
  event.preventDefault();
  send();
});

input.addEventListener('keydown', (event) => {
  // Safari ends a composition before this event: there only keyCode 229 tells that the Enter
  // belongs to it.
  const composing = event.isComposing || event.keyCode === 229;
  if (event.key !== 'Enter' || event.shiftKey || composing) return;
  event.preventDefault();
  send();
});

input.addEventListener('input', () => {
  notice.textContent = '';
});
