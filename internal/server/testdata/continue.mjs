// Runs the script of the page to continue from, with as little of a browser as
// it needs, and prints what the page then shows. It takes no part in what a
// real browser decides, such as which cookies it sends.
//
// In: { page, languages, answers, clicks }. Each call takes the next of
// `answers`, a status and a body, or null when the server can't be reached, or
// "never" when it doesn't answer. One that is `late` comes
// after the next click. `clicks` are the ids to click, one by one, or "hide" and
// "return" for leaving the tab and coming back to it. With "&" between them, they
// come before the page has any answer.
// Out: { steps, focused, calls }: what shows, and what has the focus, at first
// and after each click, and what was asked for, a navigation too.
import { readFileSync } from 'node:fs';
import { setImmediate } from 'node:timers/promises';
import vm from 'node:vm';

const { page, languages, answers, clicks } = JSON.parse(readFileSync(0, 'utf8'));

// The script catches what it is thrown, so what no browser or server would
// take ends the run.
function refuse(what) {
  console.error(`not expected: ${what}`);
  process.exit(1);
}

let focused = null;
const elements = [...page.matchAll(/<\w+((?:\s+[\w-]+(?:="[^"]*")?)*)\s*>/g)]
  .map(([, text]) => Object.fromEntries([...text.matchAll(/([\w-]+)(?:="([^"]*)")?/g)].map(([, name, value]) => [name, value ?? ''])))
  .filter(({ id }) => id !== undefined)
  .map((attributes) => ({
    id: attributes.id,
    main: attributes.class === 'main',
    dataset: { state: attributes['data-state'] },
    hidden: 'hidden' in attributes,
    textContent: '',
    addEventListener(type, listener) {
      this[type] = listener;
    },
    focus() {
      if (this.hidden) refuse(`the focus on ${this.id}, which is hidden`);
      focused = this;
    },
  }));

const byId = (id) => {
  const found = elements.find((each) => each.id === id);
  if (found === undefined) throw new Error(`the page has no ${id}`);
  return found;
};

const calls = [];
let pageshow;
let visibilitychange;
const context = {
  document: {
    documentElement: { lang: 'none' },
    visibilityState: 'visible',
    // What is hidden loses the focus at once, as in Chromium.
    get activeElement() {
      return focused === null || focused.hidden ? null : focused;
    },
    addEventListener(type, listener) {
      if (type !== 'visibilitychange') refuse(type);
      visibilitychange = listener;
    },
    getElementById: byId,
    querySelectorAll(selector) {
      if (selector !== '[data-state]') refuse(selector);
      return elements.filter(({ dataset }) => dataset.state !== undefined);
    },
    querySelector(selector) {
      if (selector !== '.main:not([hidden])') refuse(selector);
      return elements.find(({ main, hidden }) => main && !hidden) ?? null;
    },
  },
  navigator: { languages },
  // A wait that is over at once, if it is one that a slow server fits in, and a
  // person too.
  AbortSignal: {
    timeout(ms) {
      if (!(ms >= 15_000 && ms <= 30_000)) refuse(`a wait of ${ms} ms`);
      return 'over';
    },
  },
  addEventListener(type, listener) {
    if (type === 'pageshow') pageshow = listener;
  },
  async fetch(path, { method, cache, signal, ...others }) {
    calls.push(`${method} ${path}`);
    // Others could leave out the session's cookie, or send it elsewhere.
    if (cache !== 'no-store' || Object.keys(others).length > 0) refuse(`a call with ${JSON.stringify({ cache, ...others })}`);
    const answer = answers.shift();
    if (answer === undefined) refuse('one call too many');
    if (answer === 'never' && signal !== 'over') return new Promise(() => {});
    if (answer === null || answer === 'never') throw new TypeError('no answer');
    if (answer.late) await pass(30);
    const body = [204, 304].includes(answer.status) ? null : answer.body;
    return new Response(body, { status: answer.status });
  },
};
for (const name of ['location', 'open']) {
  Object.defineProperty(context, name, {
    get() {
      calls.push(name);
      throw new Error('the page leaves by itself');
    },
  });
}

async function pass(turns) {
  for (let i = 0; i < turns; i++) await setImmediate();
}

const steps = [];
const focus = [];
async function look() {
  await pass(20);
  focus.push(context.document.activeElement?.id ?? '');
  steps.push({
    language: context.document.documentElement.lang,
    name: byId('name').textContent,
    visible: elements.filter(({ id, hidden }) => id !== 'name' && !hidden).map(({ id }) => id).join(' '),
  });
}

const [, script] = page.match(/<script>([^]*)<\/script>/);
vm.runInNewContext(script, context);
pageshow();
await look();
for (const step of clicks) {
  for (const id of step.split('&')) {
    if (id === 'hide' || id === 'return') {
      context.document.visibilityState = id === 'hide' ? 'hidden' : 'visible';
      visibilitychange();
      continue;
    }
    const button = byId(id);
    if (button.hidden) throw new Error(`${id} does not show`);
    button.focus();
    button.click();
  }
  await look();
}
process.stdout.write(JSON.stringify({ steps, focused: focus, calls }));
