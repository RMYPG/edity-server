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

// Shows what is for state, such as `signed-in`, or `refused:paused`, which is
// also a `refused`.
function show(state) {
  const names = [state, state.split(':')[0]];
  for (const each of document.querySelectorAll('[data-state]')) {
    each.hidden = !each.dataset.state.split(' ').some((name) => names.includes(name));
  }
}

function call(method, path) {
  return fetch(path, { method, cache: 'no-store', signal: AbortSignal.timeout(patience) });
}

// Asks who is signed in, and returns the state it is. Only a 401 says that
// nobody is: anything the server didn't say is `unavailable`.
async function ask() {
  try {
    const answer = await call('GET', '/_edity/api/session');
    if (answer.status === 401) return 'signed-out';
    if (answer.status !== 200 && answer.status !== 403) return 'unavailable';
    const { name, locale, reason } = await answer.json();
    if (answer.status === 200 && typeof name === 'string') {
      part('name').textContent = name;
      speak(locale);
      return 'signed-in';
    }
    if (answer.status === 403 && typeof reason === 'string') {
      speak(locale);
      // A newer server may give a reason this page has no words for.
      const known = ['paused', 'permission_denied', 'expired', 'no_access'].includes(reason);
      return `refused:${known ? reason : 'other'}`;
    }
  } catch {
    // Out of reach, too slow, or not the server's own answer.
  }
  return 'unavailable';
}

async function check() {
  part('sign-out-failed').hidden = true;
  show('checking');
  const state = await ask();
  show(state);
  return state;
}

async function signOut() {
  show('checking');
  let done = false;
  try {
    done = (await call('POST', '/_edity/api/auth/logout')).ok;
  } catch {
    // Perhaps only the answer was lost, so what it did is asked too.
  }
  const state = await check();
  part('sign-out-failed').hidden = done || state === 'signed-out';
}

speak();
part('retry').addEventListener('click', check);
part('sign-out').addEventListener('click', signOut);
// Also when the browser brings the page back as it was, after going Back.
addEventListener('pageshow', check);
