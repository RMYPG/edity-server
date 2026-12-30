// Ways to end up on a page of Zitadel's that has nothing more to do.
import { randomBytes } from 'node:crypto';
import { answer, authenticate, bar, expect, signIn, test } from './stack.mjs';

const continuePage = '/_edity/api/continue';
const onPassword = (url) => url.pathname === '/ui/v2/login/password';

test('going back after a sign-in, and signing in there again', async ({ page, stack }) => {
  const person = await stack.addPerson('Ada', 'view,edit,publish');
  await signIn(page, person);

  await page.goBack();
  await page.waitForURL(onPassword);
  await answer(page, { 'password-text-input': person.password });

  await page.waitForURL(continuePage);
  await expect(page.getByText('You are signed in to this site.')).toBeVisible();
  await page.getByRole('link', { name: `Continue as ${person.name}` }).click();
  await page.waitForURL('/');
  await expect(bar(page)).toBeVisible();
});

/** Asks for a new password on the way to the Site, and returns the mailed link. */
async function forget(page, person, stack) {
  await page.goto('/_edity/login');
  await answer(page, { 'username-text-input': person.email });
  await page.waitForURL(onPassword);
  await page.getByTestId('reset-button').click();
  return stack.mailedLink(person.email);
}

async function choosePassword(page, link, password) {
  await page.goto(link);
  await answer(page, { 'password-set-text-input': password, 'password-set-confirm-text-input': password });
}

const newPassword = () => `Bb2!${randomBytes(12).toString('hex')}`;

test('a new password, with the link opened in the same browser', async ({ page, context, stack }) => {
  const person = await stack.addPerson('Ada', 'view,edit,publish');
  const link = await forget(page, person, stack);
  const fromMail = await context.newPage();
  await choosePassword(fromMail, link, newPassword());
  await fromMail.waitForURL('/');
  await expect(bar(fromMail)).toContainText(person.name);
});

test('a new password, with the link opened in another browser', async ({ page, browser, stack }) => {
  const person = await stack.addPerson('Ada', 'view,edit,publish');
  const link = await forget(page, person, stack);
  const other = await browser.newContext();
  const elsewhere = await other.newPage();
  const password = newPassword();
  await choosePassword(elsewhere, link, password);
  await elsewhere.waitForURL(continuePage);
  await expect(elsewhere.getByText('You are not signed in to this site.')).toBeVisible();

  await elsewhere.getByRole('link', { name: 'Sign in' }).click();
  await authenticate(elsewhere, { ...person, password });
  await elsewhere.waitForURL('/');
  await expect(bar(elsewhere)).toBeVisible();
  await other.close();
});
