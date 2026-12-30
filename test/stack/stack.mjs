// The test stack: edity-server from this checkout with everything around it,
// on this computer alone. See "Browser tests on the whole system" in README.md.
import { spawn } from 'node:child_process';
import { readFile, writeFile } from 'node:fs/promises';
import { join } from 'node:path';
import { createInterface } from 'node:readline';
import { chromium } from '@playwright/test';
import { build, command, down, eventually, hide, hosts, isUp, logs, startServer, up } from './containers.mjs';
import { startProxy } from './proxy.mjs';
import { ask, setUp, Zitadel } from './zitadel.mjs';

const here = import.meta.dirname;
const root = join(here, '..', '..');
const dir = join(here, '.run');
const stateFile = join(dir, 'state.json');
const peopleFile = join(dir, 'people.json');

/** Runs a program of node_modules, and returns the code it ends with. */
function program(name, args, { cwd = here, env = {}, quiet = false } = {}) {
  return new Promise((resolve, reject) => {
    const running = spawn(join(here, 'node_modules', '.bin', name), args, {
      cwd,
      env: { ...process.env, ...(process.stdout.isTTY && { FORCE_COLOR: '1' }), ...env },
      stdio: ['ignore', quiet ? 'ignore' : 'pipe', 'pipe'],
    });
    for (const [from, to] of [
      [running.stdout, process.stdout],
      [running.stderr, process.stderr],
    ]) {
      if (from === null) continue;
      createInterface({ input: from }).on('line', (line) => {
        to.write(`${hide(line)}\n`);
      });
    }
    running.on('error', reject);
    running.on('close', (code) => resolve(code ?? 1));
  });
}

async function start() {
  if (await isUp()) throw new Error('A stack is already there: `mise run stack:down` removes it.');
  const started = Date.now();
  const step = (what) => console.log(`${((Date.now() - started) / 1000).toFixed(0).padStart(3)} s  ${what}`);
  const binaries = join(dir, 'bin');
  try {
    await Promise.all([
      build(root, binaries),
      program('astro', ['build'], {
        cwd: join(here, 'site'),
        env: { ASTRO_TELEMETRY_DISABLED: '1' },
        quiet: true,
      }).then((code) => {
        if (code !== 0) throw new Error('The Site did not build: run `astro build` in test/stack/site.');
      }),
    ]);
    step('the server and the Site are built');
    const { port, admin, passwords } = await up(dir);
    step('the containers run');
    await eventually(
      'Zitadel',
      async () => {
        const { status } = await ask(port, hosts.auth, '/debug/ready');
        if (status !== 200) throw new Error(`HTTP ${status}`);
      },
      180,
    );
    step('Zitadel is ready');
    const set = await setUp(new Zitadel({ port, admin }));
    const zitadel = new Zitadel({ port, admin, ...set });
    await startServer(dir, root, binaries, passwords, set);
    const [developer, editor, stranger] = await Promise.all(
      ['Developer', 'Editor', 'Stranger'].map((name) => eventually(name, () => zitadel.addPerson(name))),
    );
    const { organization } = await eventually('the first Organization', () =>
      command(
        ...[passwords, 'setup', '-developer-subject', developer.subject, '-developer-name', developer.name],
        ...['-administrator-subject', editor.subject, '-administrator-name', editor.name],
        ...['-organization', 'Test bakery', '-site', 'bakery', '-permissions', 'view,edit,publish'],
        ...['-reason', 'the test stack'],
      ),
    );
    const secretly = { mode: 0o600 };
    await writeFile(
      stateFile,
      JSON.stringify({ port, admin, passwords, ...set, organization, developer: developer.subject }),
      secretly,
    );
    await writeFile(peopleFile, JSON.stringify({ editor, stranger }, null, 2), secretly);
    await eventually('the hosted login', async () => {
      const { status } = await ask(port, hosts.auth, '/ui/v2/login/ready');
      if (status !== 200) throw new Error(`HTTP ${status}`);
    });
    await eventually('the server', async () => {
      const { status } = await ask(port, hosts.site, '/_edity/api/session');
      if (status !== 401) throw new Error(`HTTP ${status}`);
    });
    step('everything is ready');
    return port;
  } catch (error) {
    await logs().catch(() => {});
    await down(dir);
    throw error;
  }
}

async function readState() {
  try {
    return JSON.parse(await readFile(stateFile, 'utf8'));
  } catch {
    throw new Error('No stack is running: start one with `mise run stack:up`.');
  }
}

async function tests(args) {
  const { port } = await readState();
  const proxy = await startProxy(port);
  try {
    const env = { EDITY_STACK_PROXY: proxy.address, EDITY_STACK_STATE: stateFile };
    const run = (more) =>
      program('playwright', ['test', '--pass-with-no-tests', ...args], { env: { ...env, ...more } });
    const together = await run({});
    // Those that stop the database or pause the Site, which all others feel.
    const alone = await run({ EDITY_STACK_ALONE: '1' });
    return together || alone;
  } finally {
    proxy.stop();
  }
}

const commands = {
  async up() {
    const port = await start();
    console.log(`
The Site:     https://${hosts.site}/  (to sign in: /_edity/login)
The mailbox:  https://${hosts.mail}/
Two accounts: ${peopleFile}
              "editor" may do everything on the Site, "stranger" nothing.

These addresses exist only for a browser that is told where they are:
  mise run stack:open
or your own Chrome, with a profile only for this:
  chrome --user-data-dir=<an empty folder> --ignore-certificate-errors \\
    --host-resolver-rules="MAP *.edity.test:443 127.0.0.1:${port}" https://${hosts.site}/

\`mise run stack:test\` tests this stack and leaves it. \`mise run stack:down\` removes it.`);
  },
  async down() {
    await down(dir);
  },
  async open() {
    const { port } = await readState();
    const proxy = await startProxy(port);
    const browser = await chromium.launch({ headless: false, proxy: { server: proxy.address } });
    const page = await browser.newPage({ ignoreHTTPSErrors: true, viewport: null });
    const closed = new Promise((resolve) => browser.on('disconnected', resolve));
    page.on('close', () => browser.close());
    await page.goto(`https://${hosts.site}/_edity/login`);
    await closed;
    proxy.stop();
  },
  async test(args) {
    if (await isUp()) return tests(args);
    for (const signal of ['SIGINT', 'SIGTERM']) {
      process.once(signal, () => void down(dir).finally(() => process.exit(1)));
    }
    await start();
    try {
      const failed = await tests(args);
      if (failed) await logs(15);
      return failed;
    } finally {
      await down(dir);
    }
  },
};

const [name, ...args] = process.argv.slice(2);
if (!Object.hasOwn(commands, name)) {
  console.error(`usage: stack.mjs ${Object.keys(commands).join('|')}`);
  process.exit(2);
}
process.exitCode = (await commands[name](args)) ?? 0;
