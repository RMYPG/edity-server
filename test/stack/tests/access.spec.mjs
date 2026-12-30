// What changes for someone who is signed in already.
import { authenticate, bar, cookies, expect, session, signIn, test, title } from './stack.mjs';

/** Changes the title in the open Editor and publishes, and returns the answer. */
async function publish(page) {
  await page.getByRole('heading', { name: title }).fill('Another title');
  const published = page.waitForResponse('/_edity/api/publish');
  await bar(page).getByRole('button', { name: 'Publish' }).click();
  const answer = await published;
  const text = await answer.text();
  return { status: answer.status(), ...(text.startsWith('{') && JSON.parse(text)) };
}

const alert = (page) => page.locator('edity-root').getByRole('alert');

test('someone who may only edit is told so, and cannot publish', async ({ page, stack }) => {
  await signIn(page, await stack.addPerson('Ada', 'view,edit'));
  expect(await session(page)).toMatchObject({
    status: 200,
    permissions: ['view', 'edit'],
    reason: 'permission_denied',
  });
  await expect(alert(page)).toContainText("You don't have permission to publish this site.");
  await page.getByRole('heading', { name: title }).fill('Another title');
  await expect(bar(page)).toContainText('1 change');
  await expect(bar(page).getByRole('button', { name: 'Publish' })).toBeDisabled();

  // Also when the page is not asked.
  const refused = await page.evaluate(async () => {
    const body = JSON.stringify({
      page: 'home',
      changes: [{ path: 'title', before: 'Bread', after: 'Another title' }],
    });
    const headers = { 'content-type': 'application/json' };
    const answer = await fetch('/_edity/api/publish', { method: 'POST', headers, body });
    return { status: answer.status, text: await answer.text() };
  });
  expect(refused.status).toBe(403);
  expect(JSON.parse(refused.text)).toEqual({ reason: 'permission_denied' });
});

test('access removed from someone signed in stops them, and works again once given back', async ({
  page,
  context,
  stack,
}) => {
  const person = await stack.addPerson('Ada', 'view,edit,publish');
  await signIn(page, person);

  await stack.revoke(person);
  expect(await publish(page)).toEqual({ status: 403, reason: 'no_access' });
  await expect(alert(page)).toContainText('You no longer have access to this site.');
  expect(await session(page)).toMatchObject({ status: 403, reason: 'no_access' });
  await page.reload();
  await expect(alert(page)).toContainText('You no longer have access to this site.');
  await expect(bar(page)).toHaveCount(0);
  await page.goto('/_edity/api/continue');
  await expect(page.getByText('You are signed in, but you have no access to this site.')).toBeVisible();
  expect(await cookies(context)).toEqual(['edity', 'edity_session']);

  await stack.grant(person, 'view,edit,publish');
  await page.goto('/');
  await expect(bar(page)).toBeVisible();
});

test('a paused Site stops someone signed in until it resumes @alone', async ({ page, browser, stack }) => {
  const person = await stack.addPerson('Ada', 'view,edit,publish');
  await signIn(page, person);
  const other = await browser.newContext();
  const newcomer = await other.newPage();

  await stack.edity('pause', '-site', 'bakery');
  try {
    expect(await publish(page)).toEqual({ status: 403, reason: 'paused' });
    await expect(alert(page)).toContainText('Publishing this site is paused.');
    expect(await session(page)).toMatchObject({ status: 403, reason: 'paused' });
    await page.reload();
    await expect(alert(page)).toContainText('Editing this site is paused.');
    await expect(bar(page)).toHaveCount(0);

    // A pause doesn't stop viewing, which is all that signing in takes.
    await newcomer.goto('/_edity/login');
    await authenticate(newcomer, person);
    await newcomer.waitForURL('/');
    await expect(alert(newcomer)).toContainText('Editing this site is paused.');
    await newcomer.goto('/_edity/api/continue');
    await expect(newcomer.getByText('You are signed in, but editing this site is paused.')).toBeVisible();
  } finally {
    await stack.edity('resume', '-site', 'bakery');
  }

  await page.reload();
  await expect(bar(page)).toBeVisible();
  await other.close();
});
