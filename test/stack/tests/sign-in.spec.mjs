import { bar, cookies, expect, expectVisitorsPage, session, signIn, test, title, authenticate } from './stack.mjs';

test('someone with access signs in, edits, signs out and has to sign in again', async ({ page, context, stack }) => {
  const person = await stack.addPerson('Ada', 'view,edit,publish');
  await signIn(page, person);
  await expect(bar(page)).toContainText(person.name);
  expect(await session(page)).toMatchObject({ status: 200, permissions: ['view', 'edit', 'publish'] });
  await expect(bar(page)).not.toContainText('1 change');
  await page.getByRole('heading', { name: title }).fill('Another title');
  await expect(bar(page)).toContainText('1 change');

  // The Editor asks first, since there is a Draft.
  page.once('dialog', (dialog) => dialog.accept());
  await bar(page).getByRole('button', { name: 'Sign out' }).click();
  await expect(bar(page)).toHaveCount(0);
  await expect.poll(() => cookies(context)).toEqual([]);
  expect(await session(page)).toEqual({ status: 401 });
  await page.reload({ waitUntil: 'networkidle' });
  await expect(page.locator('edity-root')).toHaveCount(0);
  await expectVisitorsPage(page);

  // Zitadel still has a session of its own, which is not enough.
  await page.goto('/_edity/login');
  await authenticate(page, person);
  await page.waitForURL('/');
  await expect(bar(page)).toContainText('1 change');
  await expect(page.getByRole('heading', { name: 'Another title' })).toBeVisible();
});

test('someone with no access is refused', async ({ page, context, stack }) => {
  const stranger = await stack.addPerson('Sam');
  const callback = page.waitForResponse(/\/_edity\/api\/auth\/callback/);
  await page.goto('/_edity/login');
  await authenticate(page, stranger);
  expect((await callback).status()).toBe(403);
  await expect(page.locator('#problem')).toHaveText(/You have no Sites yet\. \(no_access\)$/);
  await expect(page.getByRole('link', { name: 'Sign in' })).toBeVisible();

  expect(await cookies(context)).toEqual([]);
  expect(await session(page)).toEqual({ status: 401 });
  await expectVisitorsPage(page);
});

test('someone with no access, in a browser where another is signed in, ends that session', async ({
  page,
  context,
  stack,
}) => {
  const [person, stranger] = await Promise.all([stack.addPerson('Ada', 'view,edit'), stack.addPerson('Sam')]);
  await signIn(page, person);
  await page.goto('/_edity/api/continue');
  await page.getByRole('link', { name: 'Use another account' }).click();
  await authenticate(page, stranger);
  await expect(page.locator('#problem')).toContainText('You have no Sites yet. (no_access)');
  expect(await cookies(context)).toEqual([]);
  await expectVisitorsPage(page);
});

// Zitadel itself refuses them while the sign-in asks for the organization of
// Edity's people. The browser can change that, and then only the server is left
// to refuse. It learns their organization in the first case. In the second,
// Zitadel doesn't tell it.
for (const [change, scopeFor] of [
  ['asking for that one', (organization) => [`urn:zitadel:iam:org:id:${organization}`]],
  ['asking for none', () => []],
]) {
  test(`an account of another organization is refused, ${change}`, async ({ page, context, stack }) => {
    const { applicationsId } = stack.state;
    const outsider = await stack.zitadel.addPerson('Olga', applicationsId);
    const answered = await context.request.get('/_edity/login', { maxRedirects: 0 });
    const zitadel = new URL(answered.headers().location);
    const asked = zitadel.searchParams.get('scope').split(' ');
    const kept = asked.filter((scope) => !scope.startsWith('urn:zitadel:iam:org:id:'));
    expect(kept).toHaveLength(asked.length - 1);
    zitadel.searchParams.set('scope', [...kept, ...scopeFor(applicationsId)].join(' '));

    const callback = page.waitForResponse(/\/_edity\/api\/auth\/callback/);
    await page.goto(zitadel.href);
    await authenticate(page, outsider);
    expect((await callback).status()).toBe(403);
    await expect(page.locator('#problem')).toHaveText(/This account is not one of Edity's.*\(wrong_account\)$/);
    expect(await cookies(context)).toEqual([]);
    expect(await session(page)).toEqual({ status: 401 });
  });
}
