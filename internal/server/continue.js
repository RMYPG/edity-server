'use strict';
// The page to continue from says nothing about the session until this script
// has asked for it. The session's cookie is SameSite=Strict: whoever arrives
// from another site, such as Zitadel, doesn't send it, but this page's own
// calls do. It never leaves the page by itself: only a click does.

// How long to wait for an answer, in ms. The server waits up to 5 seconds for
// its database, more than once.
const patience = 20_000;

const part = (id) => document.getElementById(id);

// As the Editor chooses its language: the session's, else the first of the
// browser's that it speaks, else English.
function speak(locale) {
  const spoken = [locale, ...navigator.languages]
    .map((tag) => tag?.split(/[-_]/)[0].toLowerCase())
    .find((language) => language === 'es' || language === 'en');
  document.documentElement.lang = spoken ?? 'en';
}

// Whether what had the keyboard's focus is gone, and the focus with it.
let lostFocus = false;

// Shows what is for state, such as `signed-in`, or `refused:paused`, which is
// also a `refused`. A focus that is lost goes to the main action.
function show(state) {
  const names = [state, state.split(':')[0]];
  const focused = document.activeElement;
  for (const each of document.querySelectorAll('[data-state]')) {
    each.hidden = !each.dataset.state.split(' ').some((name) => names.includes(name));
  }
  lostFocus ||= focused?.hidden === true;
  const main = document.querySelector('.main:not([hidden])');
  if (lostFocus && main !== null) {
    main.focus();
    lostFocus = false;
  }
}

function call(method, path) {
  return fetch(path, { method, cache: 'no-store', signal: AbortSignal.timeout(patience) });
}

// Asks who is signed in, and returns the state it is, with their name and
// language when the server gives them. Only a 401 says that nobody is:
// anything the server didn't say is `unavailable`.
async function ask() {
  try {
    const answer = await call('GET', '/_edity/api/session');
    if (answer.status === 401) return { state: 'signed-out' };
    if (answer.status !== 200 && answer.status !== 403) return { state: 'unavailable' };
    const { name, locale, reason } = await answer.json();
    if (answer.status === 200 && typeof name === 'string') {
      return { state: 'signed-in', name, locale };
    }
    if (answer.status === 403 && typeof reason === 'string') {
      // A newer server may give a reason this page has no words for.
      const known = ['paused', 'permission_denied', 'expired', 'no_access'].includes(reason);
      return { state: `refused:${known ? reason : 'other'}`, locale };
    }
  } catch {
    // Out of reach, too slow, or not the server's own answer.
  }
  return { state: 'unavailable' };
}

// Counts the questions and the sign-outs, so that an answer from before the last
// one isn't shown.
let asked = 0;

// After a sign-out, signedOut is whether the server did it. Then nobody is
// signed in here, even when it can't be asked again.
async function update(signOutFailed, signedOut = false) {
  const mine = ++asked;
  const { state: found, name, locale } = await ask();
  if (mine !== asked) return;
  const state = signedOut && found === 'unavailable' ? 'signed-out' : found;
  if (name !== undefined) part('name').textContent = name;
  if (locale !== undefined) speak(locale);
  part('sign-out-failed').hidden = !signOutFailed || state === 'signed-out';
  show(state);
}

function check() {
  part('sign-out-failed').hidden = true;
  show('checking');
  return update(false);
}

let signingOut = false;

async function signOut() {
  signingOut = true;
  asked++;
  part('sign-out-failed').hidden = true;
  show('checking');
  let done = false;
  try {
    done = (await call('POST', '/_edity/api/auth/logout')).status === 204;
  } catch {
    // Perhaps only the answer was lost, so what it did is asked too.
  }
  await update(!done, done);
  signingOut = false;
}

speak();
part('retry').addEventListener('click', check);
part('sign-out').addEventListener('click', signOut);
// Also when the browser brings the page back as it was, after going Back.
addEventListener('pageshow', check);
// Another tab may have signed out, or in with another account, since. What the
// page shows stays until the answer. A sign-out asks by itself once it is done.
document.addEventListener('visibilitychange', () => {
  if (document.visibilityState !== 'visible' || signingOut) return;
  update(!part('sign-out-failed').hidden);
});
