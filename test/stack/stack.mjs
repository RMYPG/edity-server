// The test stack: edity-server from this checkout with everything around it,
// on this computer alone. See "Browser tests on the whole system" in README.md.
import { spawn } from 'node:child_process';
import { access, mkdtemp, readFile, rename, rm, writeFile } from 'node:fs/promises';
import { join } from 'node:path';
import { createInterface } from 'node:readline';
import { chromium } from '@playwright/test';
import {
  all,
  build,
  clear,
  command,
  down,
  eventually,
  hide,
  hosts,
  logs,
  pull,
  startServer,
  stopping,
  up,
} from './containers.mjs';
import { startProxy } from './proxy.mjs';
import { ask, setUp, Zitadel } from './zitadel.mjs';

const here = import.meta.dirname;
const root = join(here, '..', '..');
const dir = join(here, '.run');
const stateFile = join(dir, 'state.json');
const peopleFile = join(dir, 'people.json');
// The process that starts the stack or tests it. A stack that `up` left running
// has none until it is tested.
const ownerFile = join(dir, 'owner');

/** Runs a program of node_modules, and returns the code it ends with. */
function program(name, args, { cwd = here, env = {}, quiet = false } = {}) {
  return new Promise((resolve, reject) => {
    const running = spawn(join(here, 'node_modules', '.bin', name), args, {
      cwd,
      env: { ...process.env, ...(process.stdout.isTTY && { FORCE_COLOR: '1' }), ...env },
      stdio: ['ignore', quiet ? 'ignore' : 'pipe', 'pipe'],
      signal: stopping.signal,
      killSignal: 'SIGINT',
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
    let failure;
    running.on('error', (error) => (failure ??= error));
    running.on('close', (code) => (failure ? reject(failure) : resolve(code ?? 1)));
  });
}

const exists = (file) =>
  access(file).then(
    () => true,
    () => false,
  );

/** Refuses while another process starts, tests or removes this stack. */
async function refuseIfOwned() {
  const owner = await readFile(ownerFile, 'utf8').catch(() => '');
  if (owner === '') return;
  // Its number may be another program's by now, such as after a restart.
  const running = await new Promise((resolve) => {
    const asked = spawn('ps', ['-o', 'args=', '-p', owner], { stdio: ['ignore', 'pipe', 'ignore'] });
    let text = '';
    asked.stdout.on('data', (part) => (text += part));
    asked.on('error', () => resolve(false));
    asked.on('close', () => resolve(text.includes('stack.mjs')));
  });
  if (running) throw new Error(`Another run has this checkout's stack, process ${owner}: wait for it or stop it.`);
}

/**
 * Makes the directory of this run, or refuses when there is one. It appears
 * complete, so of two starts at once only one gets it. Only this user can enter
 * it, so the files inside can be readable by the containers' users.
 */
async function claim() {
  const mine = await mkdtemp(`${dir}-`);
  try {
    await writeFile(join(mine, 'owner'), `${process.pid}`);
    await rename(mine, dir);
  } catch (error) {
    await rm(mine, { recursive: true });
    if (!['ENOTEMPTY', 'EEXIST'].includes(error.code)) throw error;
    await refuseIfOwned();
    throw new Error('This checkout has a stack already: `mise run stack:down` removes it.');
  }
}

/** Lets what runs end in order when someone stops it. */
function stopInOrder(message) {
  for (const signal of ['SIGINT', 'SIGTERM', 'SIGHUP']) {
    process.on(signal, () => {
      if (!stopping.signal.aborted) console.error(message);
      stopping.abort(new Error('Stopped before the end.'));
    });
  }
}

async function start() {
  stopInOrder('Stopping: everything is removed first.');
  await claim();
  const started = Date.now();
  const step = (what) => console.log(`${((Date.now() - started) / 1000).toFixed(0).padStart(3)} s  ${what}`);
  const binaries = join(dir, 'bin');
  try {
    // Left by a run whose directory is gone.
    await clear();
    await all([
      pull(),
      build(root, binaries),
      program('astro', ['build'], {
        cwd: join(here, 'site'),
        env: { ASTRO_TELEMETRY_DISABLED: '1' },
        quiet: true,
      }).then((code) => {
        if (code !== 0) throw new Error('The Site did not build: run `astro build` in test/stack/site.');
      }),
    ]);
    step('the server and the Site are built, and the images are here');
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
    const [developer, editor, stranger] = await all(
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
    stopping.signal.throwIfAborted();
    step('everything is ready');
    return port;
  } catch (error) {
    if (!stopping.signal.aborted) await logs().catch(() => {});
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

/**
 * Tests a stack that `up` left, and leaves it. Meanwhile nobody else tests or
 * removes it: some of the tests stop its database or pause its Site.
 */
async function testsOfRunning(args) {
  stopInOrder('Stopping: the stack stays.');
  try {
    // wx: of two at once, only one makes it.
    await writeFile(ownerFile, `${process.pid}`, { flag: 'wx' });
  } catch (error) {
    if (error.code !== 'EEXIST') throw error;
    await refuseIfOwned();
    throw new Error('A run that tested this stack was cut short: `mise run stack:down` removes it.');
  }
  try {
    return await tests(args);
  } finally {
    await rm(ownerFile, { force: true });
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
    // From here on it stays.
    await rm(ownerFile);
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
    await refuseIfOwned();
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
    if (await exists(stateFile)) return testsOfRunning(args);
    await start();
    try {
      const failed = await tests(args);
      if (failed && !stopping.signal.aborted) await logs(15);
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
try {
  process.exitCode = (await commands[name](args)) ?? 0;
} catch (error) {
  console.error(
    hide(stopping.signal.aborted ? stopping.signal.reason.message : `${error.message}\n${error.cause ?? ''}`),
  );
  process.exitCode = 1;
}
