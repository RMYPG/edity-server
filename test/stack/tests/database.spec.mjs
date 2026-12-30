import { authenticate, bar, cookies, expect, expectVisitorsPage, session, signIn, test, title } from './stack.mjs';

test('without the database the page serves and nobody edits @alone', async ({ page, context, browser, stack }) => {
  const person = await stack.addPerson('Ada', 'view,edit,publish');
  await signIn(page, person);
  const open = await context.newPage();
  await open.goto('/');
  await expect(bar(open)).toBeVisible();
  const started = await stack.serverStart();
  const other = await browser.newContext();
  const newcomer = await other.newPage();

  await stack.stopDatabase();
  try {
    // The page is there, without the Editor, and the session is kept.
    const asked = page.waitForResponse('/_edity/api/session');
    await expectVisitorsPage(page);
    expect((await asked).status()).toBe(503);
    expect(await session(page)).toEqual({ status: 503 });
    expect(await cookies(context)).toEqual(['edity', 'edity_session']);

    // An Editor that was open already can't publish.
    await open.getByRole('heading', { name: title }).fill('Another title');
    const published = open.waitForResponse('/_edity/api/publish');
    await bar(open).getByRole('button', { name: 'Publish' }).click();
    expect((await published).status()).toBe(503);

    // Nobody signs in.
    const callback = newcomer.waitForResponse(/\/_edity\/api\/auth\/callback/);
    await newcomer.goto('/_edity/login');
    await authenticate(newcomer, person);
    expect((await callback).status()).toBe(503);
    await expect(newcomer.locator('#problem')).toHaveText(/The login can't go on for now: log in again later\.$/);
    expect(await cookies(other)).toEqual([]);
  } finally {
    await stack.startDatabase();
  }

  await page.goto('/');
  await expect(bar(page)).toBeVisible();
  await signIn(newcomer, person);
  expect(await stack.serverStart()).toBe(started);
  await other.close();
});
