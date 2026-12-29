// Runs the script of the page to continue from, with as little of a browser as
// it needs, and prints what the page then shows. It takes no part in what a
// real browser decides, such as which cookies it sends.
//
// In: { page, languages, answers, clicks }. Each call takes the next of
// `answers`, a status and a body, or null when the server can't be reached, or
// "never" when it doesn't answer. `clicks` are the ids to click, one by one.
// Out: { steps, calls }: what shows at first and after each click, and what was
// asked for, a navigation too.
import { readFileSync } from 'node:fs';
import { setImmediate } from 'node:timers/promises';
import vm from 'node:vm';

const { page, languages, answers, clicks } = JSON.parse(readFileSync(0, 'utf8'));

const elements = [...page.matchAll(/<\w+((?:\s+[\w-]+(?:="[^"]*")?)*)\s*>/g)]
  .map(([, text]) => Object.fromEntries([...text.matchAll(/([\w-]+)(?:="([^"]*)")?/g)].map(([, name, value]) => [name, value ?? ''])))
  .filter(({ id }) => id !== undefined)
  .map((attributes) => ({
    id: attributes.id,
    dataset: { state: attributes['data-state'] },
    hidden: 'hidden' in attributes,
    textContent: '',
    addEventListener(type, listener) {
      this[type] = listener;
    },
  }));

const byId = (id) => {
  const found = elements.find((each) => each.id === id);
  if (found === undefined) throw new Error(`the page has no ${id}`);
  return found;
};

const calls = [];
let pageshow;
const context = {
  document: {
    documentElement: { lang: 'none' },
    getElementById: byId,
    querySelectorAll(selector) {
      if (selector !== '[data-state]') throw new Error(`not expected: ${selector}`);
      return elements.filter(({ dataset }) => dataset.state !== undefined);
    },
  },
  navigator: { languages },
  // A wait that is over at once.
  AbortSignal: { timeout: () => 'over' },
  addEventListener(type, listener) {
    if (type === 'pageshow') pageshow = listener;
  },
  async fetch(path, { method, signal }) {
    calls.push(`${method} ${path}`);
    const answer = answers.shift();
    if (answer === undefined) throw new Error('one call too many');
    if (answer === 'never' && signal !== 'over') return new Promise(() => {});
    if (answer === null || answer === 'never') throw new TypeError('no answer');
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

async function shown() {
  for (let i = 0; i < 20; i++) await setImmediate();
  return {
    language: context.document.documentElement.lang,
    name: byId('name').textContent,
    visible: elements.filter(({ id, hidden }) => id !== 'name' && !hidden).map(({ id }) => id).join(' '),
  };
}

const [, script] = page.match(/<script>([^]*)<\/script>/);
vm.runInNewContext(script, context);
pageshow();
const steps = [await shown()];
for (const id of clicks) {
  if (byId(id).hidden) throw new Error(`${id} does not show`);
  byId(id).click();
  steps.push(await shown());
}
process.stdout.write(JSON.stringify({ steps, calls }));
