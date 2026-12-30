import { bar, cookies, expect, expectVisitorsPage, session, signIn, test, authenticate } from './stack.mjs';

test('someone with access signs in, edits and signs out', async ({ page, context, stack }) => {
  const person = await stack.addPerson('Ada', 'view,edit,publish');
  await signIn(page, person);
  await expect(bar(page)).toContainText(person.name);
  expect(await session(page)).toMatchObject({ status: 200, permissions: ['view', 'edit', 'publish'] });

  await bar(page).getByRole('button', { name: 'Sign out' }).click();
  await expect(bar(page)).toHaveCount(0);
  await expect.poll(() => cookies(context)).toEqual([]);
  expect(await session(page)).toEqual({ status: 401 });
  await page.reload({ waitUntil: 'networkidle' });
  await expect(page.locator('edity-root')).toHaveCount(0);
  await expectVisitorsPage(page);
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
