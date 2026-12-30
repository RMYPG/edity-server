// Zitadel's side of the stack: its API, how it is set up and its accounts.
import { randomBytes, sign } from 'node:crypto';
import { request } from 'node:https';
import { eventually, hosts, names } from './containers.mjs';

/** Asks one of the stack's addresses, without a browser. */
export function ask(port, host, path, { method = 'GET', headers = {}, body } = {}) {
  return new Promise((resolve, reject) => {
    const sent = request(
      {
        host: '127.0.0.1',
        port,
        servername: host,
        path,
        method,
        headers: { host, ...headers },
        // It goes to this computer, and the certificate is a throwaway.
        rejectUnauthorized: false,
        timeout: 30_000,
      },
      (answer) => {
        const parts = [];
        answer.on('data', (part) => parts.push(part));
        answer.on('error', reject);
        answer.on('end', () =>
          resolve({ status: answer.statusCode, headers: answer.headers, text: Buffer.concat(parts).toString() }),
        );
      },
    );
    sent.on('timeout', () => sent.destroy(new Error(`${host}${path}: no answer`)));
    sent.on('error', reject);
    sent.end(body);
  });
}

/** Zitadel's API, as an administrator of the whole instance. */
export class Zitadel {
  constructor({ port, admin, organizationId }) {
    Object.assign(this, { port, admin, organizationId });
  }

  async call(method, path, body, organization) {
    const answer = await ask(this.port, hosts.auth, path, {
      method,
      headers: {
        authorization: `Bearer ${this.#token()}`,
        'content-type': 'application/json',
        ...(path.startsWith('/zitadel.') && { 'connect-protocol-version': '1' }),
        ...(organization && { 'x-zitadel-orgid': organization }),
      },
      body: body && JSON.stringify(body),
    });
    if (answer.status !== 200) {
      throw new Error(`Zitadel, ${path}: ${answer.status} ${answer.text.slice(0, 300)}`);
    }
    return JSON.parse(answer.text || '{}');
  }

  #token() {
    const now = Math.floor(Date.now() / 1000);
    const part = (value) => Buffer.from(JSON.stringify(value)).toString('base64url');
    const signed = `${part({ alg: 'RS256', typ: 'JWT' })}.${part({
      iss: 'edity-stack',
      sub: 'edity-stack',
      aud: `https://${hosts.auth}`,
      iat: now - 30,
      exp: now + 300,
    })}`;
    return `${signed}.${sign('sha256', signed, this.admin).toString('base64url')}`;
  }

  /** Adds an account, by default to the organization of Edity's people. */
  async addPerson(name, organizationId = this.organizationId) {
    const id = `${name.toLowerCase()}-${randomBytes(4).toString('hex')}`;
    const email = `${id}@people.test`;
    const password = `Aa1!${randomBytes(12).toString('hex')}`;
    const { id: subject } = await this.call('POST', '/zitadel.user.v2.UserService/CreateUser', {
      organizationId,
      username: email,
      human: {
        profile: { givenName: name, familyName: 'Tester', preferredLanguage: 'en' },
        email: { email, isVerified: true },
        password: { password, changeRequired: false },
      },
    });
    // The hosted login looks people up in a list that follows a little later.
    await eventually(email, async () => {
      const { result = [] } = await this.call('POST', '/zitadel.user.v2.UserService/ListUsers', {
        queries: [{ loginNameQuery: { loginName: email } }],
      });
      if (result.length !== 1) throw new Error('not listed yet');
    });
    return { subject, name: `${name} Tester`, email, password };
  }
}

/**
 * Sets Zitadel up as Edity needs it (README, "Login"), and returns the client,
 * the organization of Edity's people and the one its Project is in.
 */
export async function setUp(zitadel) {
  const post = (path, body, organization) =>
    // What one call made may take a moment to show in the next.
    eventually(path, () => zitadel.call('POST', path, body, organization), 30);

  // Each organization has a policy of its own or follows the first one.
  // This part of the API starts to answer a little after Zitadel is ready.
  const { policy } = await eventually('the login policy', () => zitadel.call('GET', '/admin/v1/policies/login'));
  const closed = { ...policy, allowRegister: false, allowExternalIdp: false, mfaInitSkipLifetime: '0s' };
  delete closed.details;
  delete closed.isDefault;
  await Promise.all([
    zitadel.call('PUT', '/admin/v1/policies/login', closed),
    zitadel.call('PUT', '/admin/v1/restrictions', { disallowPublicOrgRegistration: true }),
    post('/admin/v1/email/smtp', {
      senderAddress: 'login@edity.test',
      senderName: 'Edity test stack',
      host: `${names.mail}:1025`,
      tls: false,
      none: {},
    }).then(({ id }) => post(`/admin/v1/email/${id}/_activate`, {})),
  ]);

  const organization = async (name) =>
    (await zitadel.call('POST', '/zitadel.org.v2.OrganizationService/AddOrganization', { name })).organizationId;
  const [people, applications] = await Promise.all(['People', 'Applications'].map(organization));
  await post(
    '/management/v1/policies/login',
    { ...closed, defaultRedirectUri: `https://${hosts.site}/_edity/api/continue` },
    people,
  );
  const { projectId } = await post('/zitadel.project.v2.ProjectService/CreateProject', {
    organizationId: applications,
    name: 'Edity',
    projectAccessRequired: true,
  });
  await post('/zitadel.project.v2.ProjectService/CreateProjectGrant', { projectId, grantedOrganizationId: people });
  const { oidcConfiguration } = await post('/zitadel.application.v2.ApplicationService/CreateApplication', {
    projectId,
    name: 'edity-server',
    oidcConfiguration: {
      redirectUris: [`https://${hosts.site}/_edity/api/auth/callback`],
      responseTypes: ['OIDC_RESPONSE_TYPE_CODE'],
      grantTypes: ['OIDC_GRANT_TYPE_AUTHORIZATION_CODE'],
      applicationType: 'OIDC_APP_TYPE_WEB',
      authMethodType: 'OIDC_AUTH_METHOD_TYPE_NONE',
      version: 'OIDC_VERSION_1_0',
    },
  });
  return { organizationId: people, applicationsId: applications, clientId: oidcConfiguration.clientId };
}
