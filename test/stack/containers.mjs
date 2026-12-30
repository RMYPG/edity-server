// The containers of the test stack: they start, stop and are removed by name.
import { execFile } from 'node:child_process';
import { createPublicKey, generateKeyPairSync, randomBytes } from 'node:crypto';
import { chmod, cp, mkdir, rm, writeFile } from 'node:fs/promises';
import { join } from 'node:path';
import { setTimeout as sleep } from 'node:timers/promises';
import { promisify } from 'node:util';

const images = {
  postgres: 'postgres:18.6-alpine@sha256:10a5c69a83035ab5239f5620d708520e8b28f5aa1f2b20143e6024532edadfb5',
  zitadel: 'ghcr.io/zitadel/zitadel:v4.23.2@sha256:4faf6b9c782592d2292f608baa730b9f93d24bba0104d0eb77475e7f6be95323',
  login:
    'ghcr.io/zitadel/zitadel-login:v4.23.2@sha256:a1fb209813750e6ca03b04d204c90c854d9b41ad3faa9951895ad9dc493873bf',
  mail: 'axllent/mailpit:v1.35.1@sha256:1f1a10999bb1ff72519f4d2693b1e08d878dd90f3beeb6abb5ecf1889f960721',
  nginx: 'nginx:1.30.9-alpine@sha256:83cc137be6094da4a311e2882a048eb15d463ff06250f4c05dd611d27468bdce',
  // What the server's own image is built on (Dockerfile).
  static:
    'gcr.io/distroless/static-debian13:nonroot@sha256:8ce6dd87e9823c5b48dcfb2c8604714ccb351ce59607327bcc4957448da279b5',
};

/** The addresses, which only the stack's network and its proxy know. */
export const hosts = {
  site: 'site.edity.test',
  auth: 'auth.edity.test',
  mail: 'mail.edity.test',
};

const network = 'edity-stack';
const outside = 'edity-stack-outside';
export const names = {
  zitadelDatabase: 'edity-stack-zitadel-db',
  database: 'edity-stack-db',
  zitadel: 'edity-stack-zitadel',
  login: 'edity-stack-login',
  mail: 'edity-stack-mail',
  server: 'edity-stack-server',
  nginx: 'edity-stack-nginx',
};

const exec = promisify(execFile);

/**
 * Runs docker and returns what it prints. Secrets go in `env`, for a `-e NAME`
 * with no value to pass on, or in `input`: arguments show in the process list.
 */
export async function docker(args, { env = {}, input = '' } = {}) {
  const running = exec('docker', args, {
    env: { ...process.env, ...env },
    maxBuffer: 64 * 2 ** 20,
  });
  running.child.stdin.on('error', () => {}).end(input);
  return (await running).stdout.trim();
}

const secret = () => randomBytes(24).toString('hex');

/** Calls `attempt` until it doesn't throw. */
export async function eventually(what, attempt, seconds = 60) {
  const deadline = Date.now() + seconds * 1000;
  for (;;) {
    try {
      return await attempt();
    } catch (error) {
      if (Date.now() > deadline) {
        throw new Error(`${what}: not after ${seconds} s`, { cause: error });
      }
      await sleep(300);
    }
  }
}

/**
 * Takes the passwords and codes of a run out of what is printed: a failed step
 * of a browser quotes what it typed and where it was, and a log its requests.
 */
export function hide(text) {
  return text
    .replace(/\b[AB][ab][12]![0-9a-f]+/g, '(password)')
    .replace(/\b(code|state|nonce|requestId|authRequest)=[^&\s"']+/g, '$1=(hidden)');
}

/** The last lines each container logged, for a stack that didn't work. */
export async function logs(lines = 40) {
  for (const name of Object.values(names)) {
    const said = await exec('docker', ['logs', '--tail', `${lines}`, name])
      .then(({ stdout, stderr }) => stdout + stderr)
      .catch(() => 'not there\n');
    console.error(hide(`--- ${name}\n${said}`));
  }
}

export async function isUp() {
  return (await docker(['ps', '-aq', '-f', `name=^edity-stack-`])) !== '';
}

/** Removes what `up` made, whatever is left of it, and nothing else. */
export async function down(dir) {
  const gone = (error) => {
    if (!/No such|not found/i.test(error.stderr ?? '')) throw error;
  };
  await Promise.all(
    // -v: the databases' volumes have no name, and go with them.
    Object.values(names).map((name) => docker(['rm', '-f', '-v', name]).catch(gone)),
  );
  await Promise.all([network, outside].map((name) => docker(['network', 'rm', name]).catch(gone)));
  await rm(dir, { recursive: true, force: true });
}

/** Starts everything but the server, which needs what is set up in Zitadel. */
export async function up(dir) {
  // Only this user can enter it, so the files inside can be readable by the
  // containers' users.
  await mkdir(dir, { recursive: true, mode: 0o700 });
  await chmod(dir, 0o700);
  await Promise.all(['tls', 'zitadel', 'login', 'server', 'nginx'].map((d) => mkdir(join(dir, d))));

  await certificate(dir);
  const admin = keyPair();
  const login = keyPair();
  const passwords = { zitadel: secret(), owner: secret(), runtime: secret(), command: secret() };
  await Promise.all([
    writeFile(join(dir, 'zitadel', 'config.yaml'), zitadelConfig(admin, login)),
    writeFile(join(dir, 'login', 'key.pem'), login),
    writeFile(join(dir, 'nginx', 'nginx.conf'), nginxConfig()),
  ]);

  // Nothing in this network reaches the internet, so the server can't call
  // GitHub, nor Zitadel its makers. nginx is also in the other one, only
  // because an internal network can't publish a port.
  await Promise.all([docker(['network', 'create', '--internal', network]), docker(['network', 'create', outside])]);
  const run = (name, args, env = {}) =>
    docker(
      ['run', '-d', '--name', name, '--network', network, ...Object.keys(env).flatMap((n) => ['-e', n]), ...args],
      { env },
    );
  const tls = ['-v', `${join(dir, 'tls')}:/tls:ro`];
  await Promise.all([
    run(names.zitadelDatabase, [images.postgres], { POSTGRES_PASSWORD: passwords.zitadel }),
    run(
      names.database,
      [
        ...tls,
        '--entrypoint',
        'sh',
        images.postgres,
        '-c',
        // PostgreSQL only takes a key that is its own.
        'install -o postgres -m 600 /tls/tls.key /tmp/tls.key && exec docker-entrypoint.sh postgres' +
          ' -c ssl=on -c ssl_cert_file=/tls/tls.crt -c ssl_key_file=/tmp/tls.key',
      ],
      { POSTGRES_PASSWORD: secret() },
    ),
    run(names.mail, [images.mail]),
    run(names.login, [...tls, '-v', `${join(dir, 'login')}:/login:ro`, images.login], {
      ZITADEL_API_URL: `https://${names.zitadel}:8080`,
      AUDIENCE: `https://${hosts.auth}`,
      ZITADEL_LOGINCLIENT_KEYFILE: '/login/key.pem',
      ZITADEL_SESSION_COOKIE_SECRET: secret(),
      NODE_EXTRA_CA_CERTS: '/tls/ca.crt',
      METADATA_SERVER_DETECTION: 'none',
    }),
    docker([
      ...['run', '-d', '--name', names.nginx, '--network', outside, '-p', '127.0.0.1::443'],
      ...tls,
      ...['-v', `${join(dir, 'nginx')}:/stack:ro`],
      ...['-v', `${join(import.meta.dirname, 'site', 'dist')}:/site:ro`],
      ...[images.nginx, 'nginx', '-c', '/stack/nginx.conf', '-g', 'daemon off;'],
    ]).then(() =>
      docker([
        ...['network', 'connect'],
        ...Object.values(hosts).flatMap((host) => ['--alias', host]),
        ...[network, names.nginx],
      ]),
    ),
  ]);
  // Over TCP: while it is being made, the database only listens on a socket.
  const accepts = (name) =>
    eventually(name, () => docker(['exec', name, 'pg_isready', '-q', '-h', '127.0.0.1', '-U', 'postgres']));
  await Promise.all([
    accepts(names.zitadelDatabase).then(() =>
      run(
        names.zitadel,
        [
          ...tls,
          ...['-v', `${join(dir, 'zitadel')}:/zitadel-config:ro`, images.zitadel, 'start-from-init'],
          ...['--masterkeyFromEnv', '--tlsMode', 'enabled', '--config', '/zitadel-config/config.yaml'],
        ],
        {
          ZITADEL_MASTERKEY: randomBytes(16).toString('hex'),
          ZITADEL_DATABASE_POSTGRES_USER_PASSWORD: secret(),
          ZITADEL_DATABASE_POSTGRES_ADMIN_PASSWORD: passwords.zitadel,
        },
      ),
    ),
    accepts(names.database).then(() => createDatabase(passwords)),
  ]);
  const [, port] = (await docker(['port', names.nginx, '443/tcp'])).split(':');
  return { port: Number(port), admin, passwords };
}

const databaseURL = (role, passwords) =>
  `postgres://edity_${role}:${passwords[role]}@${names.database}/edity?sslmode=verify-full&sslrootcert=/tls/ca.crt`;

/** Makes Edity's database, as whoever creates it does: README, "Migrations". */
async function createDatabase(passwords) {
  const roles = ['owner', 'runtime', 'command'];
  await docker(['exec', '-i', names.database, 'psql', '-qU', 'postgres', '-v', 'ON_ERROR_STOP=1'], {
    input: `${roles.map((role) => `CREATE ROLE edity_${role} LOGIN PASSWORD '${passwords[role]}';`).join('\n')}
      CREATE DATABASE edity OWNER edity_owner;
      REVOKE CONNECT ON DATABASE edity FROM PUBLIC;`,
  });
}

/** Builds the server and the migrations' command from this checkout. */
export async function build(root, out) {
  await mkdir(out, { recursive: true });
  const env = { ...process.env, CGO_ENABLED: '0', GOOS: 'linux' };
  await exec('go', ['build', '-o', out, './cmd/edity-server', 'github.com/RMYPG/migrate/cmd/migrate'], {
    cwd: root,
    env,
  });
}

/** Brings the database up to date and starts the server, from `binaries`. */
export async function startServer(dir, root, binaries, passwords, { clientId, organizationId }) {
  const files = join(dir, 'server');
  await Promise.all([
    cp(binaries, files, { recursive: true }),
    cp(join(root, 'internal/database/migrations'), join(files, 'migrations'), { recursive: true }),
    writeFile(
      join(files, 'sites.json'),
      JSON.stringify({
        sites: [{ id: 'bakery', hostnames: [hosts.site], githubRepository: 'example/bakery', locale: 'en' }],
      }),
    ),
  ]);
  const mounts = ['--network', network, '-v', `${files}:/edity:ro`, '-v', `${join(dir, 'tls')}:/tls:ro`];
  await docker(
    [
      'run',
      '--rm',
      '--name',
      names.server,
      ...mounts,
      '-e',
      'DATABASE_URL',
      images.static,
      '/edity/migrate',
      '-dir',
      '/edity/migrations',
    ],
    { env: { DATABASE_URL: databaseURL('owner', passwords) } },
  );
  const env = {
    EDITY_SITES_FILE: '/edity/sites.json',
    EDITY_PUBLISHER_GITHUB_APP_ID: '1',
    EDITY_PUBLISHER_GITHUB_APP_PRIVATE_KEY: keyPair(),
    EDITY_ZITADEL_ISSUER: `https://${hosts.auth}`,
    EDITY_ZITADEL_CLIENT_ID: clientId,
    EDITY_ZITADEL_ORGANIZATION_ID: organizationId,
    EDITY_DATABASE_URL: databaseURL('runtime', passwords),
    EDITY_SESSION_KEY: randomBytes(32).toString('base64'),
    EDITY_SITE_STATUS_URL: 'http://site-status.invalid',
    SSL_CERT_FILE: '/tls/ca.crt',
  };
  await docker(
    [
      'run',
      '-d',
      '--name',
      names.server,
      ...mounts,
      ...Object.keys(env).flatMap((n) => ['-e', n]),
      images.static,
      '/edity/edity-server',
    ],
    { env },
  );
}

/** Runs one of the server's own commands, as the role for them. */
export async function command(passwords, ...args) {
  const answer = await docker(['exec', '-e', 'EDITY_DATABASE_URL', names.server, '/edity/edity-server', ...args], {
    env: { EDITY_DATABASE_URL: databaseURL('command', passwords) },
  });
  return JSON.parse(answer);
}

function keyPair() {
  return generateKeyPairSync('rsa', {
    modulusLength: 2048,
    privateKeyEncoding: { type: 'pkcs8', format: 'pem' },
    publicKeyEncoding: { type: 'spki', format: 'pem' },
  }).privateKey;
}

/** One certificate for every address, from a CA whose key isn't kept. */
async function certificate(dir) {
  const tls = join(dir, 'tls');
  const openssl = (...args) => exec('openssl', args, { cwd: tls });
  const names_ = ['localhost', ...Object.values(hosts), names.zitadel, names.database];
  await openssl(
    ...['req', '-x509', '-newkey', 'rsa:2048', '-nodes', '-days', '2', '-subj', '/CN=edity-stack CA'],
    ...['-addext', 'keyUsage=critical,keyCertSign', '-keyout', 'ca.key', '-out', 'ca.crt'],
  );
  await openssl(
    ...['req', '-x509', '-newkey', 'rsa:2048', '-nodes', '-days', '2', '-subj', '/CN=edity-stack'],
    ...['-addext', 'basicConstraints=critical,CA:FALSE', '-addext', 'extendedKeyUsage=serverAuth'],
    ...['-addext', `subjectAltName=${names_.map((name) => `DNS:${name}`).join()}`],
    ...['-CA', 'ca.crt', '-CAkey', 'ca.key', '-keyout', 'tls.key', '-out', 'tls.crt'],
  );
  await rm(join(tls, 'ca.key'));
  await chmod(join(tls, 'tls.key'), 0o644);
}

function zitadelConfig(admin, login) {
  const user = (key, role) => ({
    KeyData: Buffer.from(createPublicKey(key).export({ type: 'spki', format: 'pem' })).toString('base64'),
    Memberships: [{ MemberType: 'System', Roles: [role] }],
  });
  // JSON is YAML too.
  return JSON.stringify({
    ExternalDomain: hosts.auth,
    ExternalPort: 443,
    ExternalSecure: true,
    TLS: { Enabled: true, KeyPath: '/tls/tls.key', CertPath: '/tls/tls.crt' },
    Database: {
      postgres: {
        Host: names.zitadelDatabase,
        Port: 5432,
        Database: 'zitadel',
        User: { Username: 'zitadel', SSL: { Mode: 'disable' } },
        Admin: { Username: 'postgres', SSL: { Mode: 'disable' } },
      },
    },
    SystemAPIUsers: {
      'edity-stack': user(admin, 'IAM_OWNER'),
      'login-client': user(login, 'IAM_LOGIN_CLIENT'),
    },
  });
}

function nginxConfig() {
  // An address in a variable is looked up when a request comes, so nginx
  // starts before what is behind it.
  const to = (address) => `set $to ${address}; proxy_pass $to;`;
  return `
events {}
http {
  include /etc/nginx/mime.types;
  access_log off;
  # Until everything has started, most errors are only that.
  error_log /dev/stderr crit;
  resolver 127.0.0.11 valid=2s;
  ssl_certificate /tls/tls.crt;
  ssl_certificate_key /tls/tls.key;
  proxy_http_version 1.1;
  proxy_buffer_size 64k;
  proxy_buffers 8 64k;
  proxy_busy_buffers_size 128k;
  proxy_set_header Host $host;
  proxy_set_header X-Forwarded-Host $host;
  proxy_set_header X-Forwarded-Proto https;
  server {
    listen 443 ssl;
    server_name ${hosts.auth};
    location /ui/v2/login { ${to(`http://${names.login}:3000`)} }
    location / { ${to(`https://${names.zitadel}:8080`)} }
  }
  server {
    listen 443 ssl;
    server_name ${hosts.mail};
    location / { ${to(`http://${names.mail}:8025`)} }
  }
  # As a real Site: only these two paths go to the server, and the Editor's
  # file, also under /_edity/, is the Site's own.
  server {
    listen 443 ssl;
    server_name ${hosts.site};
    root /site;
    location /_edity/api/ { ${to(`http://${names.server}:8080`)} }
    location = /_edity/login { ${to(`http://${names.server}:8080`)} }
    location / { try_files $uri $uri/index.html =404; }
  }
}
`;
}
