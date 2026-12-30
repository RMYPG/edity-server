// What the tests share. Import `test` and `expect` from here.
import { test as base, expect } from '@playwright/test';
import { readFile } from 'node:fs/promises';
import { command, docker, eventually, hosts, names } from '../containers.mjs';
import { ask, Zitadel } from '../zitadel.mjs';

export { expect };

/** The Site's title, as built. */
export const title = 'Bread from a street that does not exist';

export const test = base.extend({
  stack: [
    async ({}, use) => {
      await use(new Stack(JSON.parse(await readFile(process.env.EDITY_STACK_STATE, 'utf8'))));
    },
    { scope: 'worker' },
  ],
});

class Stack {
  constructor(state) {
    this.state = state;
    this.zitadel = new Zitadel(state);
  }

  /** Runs one of the server's commands that change something. */
  edity(name, ...args) {
    return command(
      ...[this.state.passwords, name, ...args],
      ...['-developer-subject', this.state.developer, '-reason', 'a test of the whole stack'],
    );
  }

  /** Adds someone new. Without Permissions, Edity doesn't know them yet. */
  async addPerson(name, permissions) {
    const person = await this.zitadel.addPerson(name);
    if (permissions !== undefined) await this.grant(person, permissions);
    return person;
  }

  grant({ subject, name }, permissions) {
    return this.edity(
      ...['grant', '-organization', this.state.organization, '-subject', subject, '-name', name],
      ...['-sites', 'bakery', '-permissions', permissions],
    );
  }

  revoke({ subject }, permissions = 'all') {
    return this.edity(
      ...['revoke', '-organization', this.state.organization, '-subject', subject],
      ...['-sites', 'bakery', '-permissions', permissions],
    );
  }

  stopDatabase() {
    return docker(['stop', names.database]);
  }

  async startDatabase() {
    await docker(['start', names.database]);
    await eventually('the database', () =>
      docker(['exec', names.database, 'pg_isready', '-q', '-h', '127.0.0.1', '-U', 'postgres']),
    );
  }

  /** Changes whenever the server's container starts. */
  serverStart() {
    return docker(['inspect', '-f', '{{.State.StartedAt}} {{.RestartCount}}', names.server]);
  }

  /** Waits for the one mail to an address, and returns the link in it. */
  mailedLink(address) {
    return eventually(`a mail to ${address}`, async () => {
      const read = async (path) => JSON.parse((await ask(this.state.port, hosts.mail, path)).text);
      const { messages } = await read(`/api/v1/search?query=${encodeURIComponent(`to:"${address}"`)}`);
      const { Text } = await read(`/api/v1/message/${messages[0].ID}`);
      return Text.match(/https:\/\/\S+/)[0].replace(/[)\]>.]+$/, '');
    });
  }
}

/** The Editor's bar, inside the Editor's own element. */
export const bar = (page) => page.locator('edity-root').getByRole('region');

/** Fills in one of the hosted login's forms, and sends it. */
export async function answer(page, fields) {
  const send = page.getByTestId('submit-button');
  // What is typed before the page's script runs is lost, and the button stays
  // disabled.
  await expect(async () => {
    for (const [field, value] of Object.entries(fields)) {
      await page.getByTestId(field).fill(value, { timeout: 5_000 });
    }
    await expect(send).toBeEnabled({ timeout: 1_000 });
  }).toPass({ timeout: 30_000 });
  await send.click();
}

/** Goes through the hosted login, from wherever it was started. */
export async function authenticate(page, { email, password }) {
  await answer(page, { 'username-text-input': email });
  await page.waitForURL((url) => url.pathname.endsWith('/password'));
  await answer(page, { 'password-text-input': password });
}

/** Signs in and waits for the Editor. */
export async function signIn(page, person) {
  await page.goto('/_edity/login');
  await authenticate(page, person);
  await page.waitForURL('/');
  await expect(bar(page)).toBeVisible();
}

/** What the server tells this browser's session, asked as the Editor does. */
export function session(page) {
  return page.evaluate(async () => {
    const answer = await fetch('/_edity/api/session', { cache: 'no-store' });
    const text = await answer.text();
    return { status: answer.status, ...(text.startsWith('{') && JSON.parse(text)) };
  });
}

/** Whether the browser keeps the session, and the mark that loads the Editor. */
export async function cookies(context) {
  const all = await context.cookies(`https://${hosts.site}/_edity/api/session`);
  return all.map(({ name }) => name).sort();
}

/** Opens the Site as anyone would, and requires that no Editor comes. */
export async function expectVisitorsPage(page) {
  const answered = await page.goto('/', { waitUntil: 'networkidle' });
  // 304 when the browser asks whether the page it has is still the last one.
  expect([200, 304]).toContain(answered.status());
  await expect(page.getByRole('heading', { name: title })).toBeVisible();
  await expect(page.locator('edity-root')).toHaveCount(0);
}
