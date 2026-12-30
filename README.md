# edity-server

The server behind [Edity](https://github.com/RMYPG/edity), the inline content editor for RMYPG's static Astro Sites. One instance in the cluster serves every Site: it handles Client login through Zitadel, validates each Publish against the Site's Field definitions read from `main`, commits it as a GitHub App and reports progress until the Release is live.

The product spec, glossary and decisions live in the `edity` repository:

- Spec: [`.scratch/edity-v1/spec.md`](https://github.com/RMYPG/edity/blob/main/.scratch/edity-v1/spec.md)
- Glossary: [`CONTEXT.md`](https://github.com/RMYPG/edity/blob/main/CONTEXT.md)
- Why this is a separate Go repository: [ADR-0005](https://github.com/RMYPG/edity/blob/main/docs/adr/0005-save-service-in-go-in-its-own-repository.md)

## Development

Every development tool is declared in `mise.toml`. Install them with:

```bash
mise install
```

Run the checks CI runs, the Go, OpenAPI and workflow linters and the tests, with:

```bash
mise run ci
```

Tests that need a database run on a real PostgreSQL, which mise installs too: each package's tests start their own, on a Unix socket in a temporary directory, and it stops with them. It needs no Docker and refuses to run as root.

`mise run stack:test` tries the whole system in browsers (see [Browser tests on the whole system](#browser-tests-on-the-whole-system)). It needs Docker, and is not part of `mise run ci`.

`mise run dev` starts the server on `localhost:8080` with the `dev` secrets of the `edity` Infisical project, which it reads as your own Infisical user: log in once with `infisical login`. It serves the Sites in [`sites.dev.json`](sites.dev.json), where `edity-sandbox` answers on `localhost`. It listens on loopback only. Until those secrets hold Zitadel's values, the placeholders in `mise.toml` let it start, and `/_edity/login` answers 503. Until they hold `EDITY_ZITADEL_ORGANIZATION_ID` and `EDITY_DATABASE_URL` as well, nobody can log in. That database needs its tables (see [Migrations](#migrations)) and a Site whose address name is `edity-sandbox` (see [Who may do what](#who-may-do-what)). Until they hold an `EDITY_SESSION_KEY`, the key is a new random one on each run, so sessions end when the server restarts. The rollout status service answers only inside the cluster, so `EDITY_SITE_STATUS_URL` is a placeholder in `mise.toml` too, and the progress of a released Publish answers 503.

`mise run check:sandbox` publishes on `RMYPG/edity-sandbox` for real, with the same secrets: it changes a Field, waits for the Release, and puts it back, so it makes two commits on the sandbox's `main` and two Releases. It also checks that a Conflict and a broken Limit commit nothing. It takes as long as two runs of the sandbox's CI, and is not part of `mise run ci`.

`mise run check:progress` only reads: it asks GitHub, as the App, how far the two Publishes `check:sandbox` made on 2026-10-29 have got, and checks that asking again costs nothing against the rate limit. Both are released, as v1.0.1 and v1.0.2, and `live`, against the rollout status the service gave on 2026-11-10, since it can't reach the service.

The tests replay what others answered, recorded once:

- `mise run record:progress` and `mise run record:issues` record GitHub's answers about `RMYPG/edity-sandbox` that `internal/progress` and `internal/issues` replay, with read-only calls made as whoever `gh` is logged in as.
- `internal/rollouttest/testdata` holds the platform's rollout status service's answers about `edity-sandbox`'s production, recorded live on 2026-11-10 in milestone 3 of the platform's [rollout status plan](https://github.com/RMYPG/platform/blob/main/docs/exec-plans/active/site-rollout-status.md). The service answers only inside the cluster, so no task records them: `internal/rollouttest` says where each comes from, and builds the answers nothing recorded as the [contract](https://github.com/RMYPG/site-status/blob/main/docs/contract.md) describes them.
- `mise run record:prettier <edity>` records what Prettier makes of `internal/content`'s cases, and `mise run generate:emoji <edity>` writes `internal/content/emoji.go`, the width tables Prettier fits lines with (see [Publish](#publish)). Both run the Prettier of the edity checkout at `<edity>`, after `mise run deps` there.
- `mise run record:core-violations <edity>` records what `@edity/core` finds in the contracts' page fixtures, which `internal/fields` compares with its own. The edity checkout has to be at the contracts tag `go.mod` pins, built with `mise run build`.

### Browser tests on the whole system

`mise run stack:test` starts a private copy of everything on this computer, tests it in Chromium, Firefox, WebKit and WebKit as an iPhone, and removes it. The copy has this checkout's server with its own database, a Zitadel with its hosted login, a mailbox that delivers nothing, and a small Site with the published Editor. It takes about three minutes. It needs Docker, OpenSSL and Playwright's browsers, which `mise run stack:browsers` downloads.

The tests are in `test/stack/tests`: signing in, editing and signing out, someone without access or of another organization, a stopped database, going back to a used sign-in, a new password, and access that is removed or paused. What follows the task goes to Playwright, such as `mise run stack:test --project=chromium -g database`.

To look around by hand:

1. `mise run stack:up` starts the same and leaves it running. It prints the addresses and the file with two accounts.
2. `mise run stack:open` opens it in a browser. The addresses end in `.test` and work only there.
3. `mise run stack:down` removes it. Until then `mise run stack:test` uses it, and leaves it.

- Every key and password is new for each copy, in `test/stack/.run`, and goes with it. The mailbox has no password: whoever uses this computer meanwhile can read what these made-up accounts receive.
- The copy can't reach the internet, so it calls no GitHub: nothing is published, and an allowed Publish answers 503. No rollout status service answers either.
- Each checkout has a copy of its own, so several can run at once. The containers and networks are called `edity-stack-<checkout>-…`, and `stack:down` removes only those of its checkout. The images stay.
- Ctrl+C while it starts or tests removes everything too.

## Configuration

The server reads its environment at startup and refuses to start if a variable is missing or invalid. It connects to its database when a request first needs it, so it starts and stays healthy without one.

| Variable | Value |
| --- | --- |
| `EDITY_ADDR` | Address to listen on, `:8080` by default |
| `EDITY_SITES_FILE` | Path of the Sites file |
| `EDITY_PUBLISHER_GITHUB_APP_ID` | ID of the `edity-publisher` GitHub App |
| `EDITY_PUBLISHER_GITHUB_APP_PRIVATE_KEY` | Its private key, in PEM |
| `EDITY_ZITADEL_ISSUER` | URL of the Zitadel instance Clients log in through, over `https` (or `http` on a loopback hostname), with no trailing slash |
| `EDITY_ZITADEL_CLIENT_ID` | ID of the server's OIDC client on it |
| `EDITY_ZITADEL_ORGANIZATION_ID` | ID of the one Zitadel organization on it that holds the accounts of Edity's people, all digits. Nobody of another one is let in |
| `EDITY_DATABASE_URL` | `postgres://` URL of [Edity's database](#who-may-do-what), with the role `edity_runtime`. It needs `sslmode=verify-full`, unless the database is on the same machine |
| `EDITY_SESSION_KEY` | 32 random bytes in base64, such as `openssl rand -base64 32`, that seal the Clients' sessions |
| `EDITY_SITE_STATUS_URL` | Address of the platform's [rollout status service](https://github.com/RMYPG/site-status), over `http` or `https`, such as `http://site-status.site-status.svc:8080` in the cluster. It takes no credentials |

The Sites file lists every Site the server works for. A request whose hostname is not listed gets 404 on every `/_edity/` route.

```json
{
  "sites": [
    {
      "id": "edity-sandbox",
      "hostnames": ["sandbox.example.com"],
      "githubRepository": "RMYPG/edity-sandbox",
      "locale": "en"
    }
  ]
}
```

The server refuses to start on a Sites file it can't read unambiguously: unknown or repeated keys (in any letter case), anything after the JSON document, or a Site field that is missing or malformed. `githubRepository` follows GitHub's naming rules, and `locale` is a BCP 47 tag such as `es` or `es-ES`. `id` is the Site's address name in [Edity's database](#who-may-do-what), today's or one it had before a rename. The server does not check at the start that the database has it: until it does, nobody can log in to the Site. The file names nothing in Kubernetes: the server asks the rollout status service about a Site by its `id`, and holds no Kubernetes credentials. The platform's Site configuration for the server must drop the `kubernetes` key that earlier Sites files had before it runs this version, since the server refuses the key.

Earlier versions needed a `zitadelRole` and a `zitadelOrganizationId` for each Site, and this one refuses both keys, so the platform changes the Sites file, the settings and the image together. `EDITY_ZITADEL_PROJECT_ID`, `EDITY_ZITADEL_SERVICE_KEY` and `EDITY_ZITADEL_SERVICE_KEY_FILE` are no longer read.

`GET /healthz` answers Kubernetes probes on any hostname. Logs are JSON lines on stdout, one per request.

## Login

A Client logs in through Zitadel with OIDC's authorization code flow and PKCE. Zitadel only tells who they are: what they may do is in [Edity's database](#who-may-do-what). `GET /_edity/login` redirects to Zitadel, and `GET /_edity/api/auth/callback` checks the login, reads the account from Zitadel's userinfo endpoint, finds its Person and asks whether they may `view` the Site. Every login asks the person to authenticate at Zitadel again, however recently they did (`prompt=login`).

An account gets 403 and no session, on a [page](#a-page-to-continue-from) with the reason in words and its code, when:

- it is of another Zitadel organization than `EDITY_ZITADEL_ORGANIZATION_ID` (`wrong_account`). The login asks Zitadel for that organization, with the scope `urn:zitadel:iam:org:id:<id>`, but the scope travels in a URL the browser can change, and Zitadel lets in accounts of the organization its Project is in. So the server checks the account's own organization, `urn:zitadel:iam:user:resourceowner:id` in userinfo. Zitadel leaves that claim out unless a scope asks for it, and a login whose scope was taken out is refused too;
- its email address isn't confirmed (`email_unverified`);
- its name can't be shown to other people: it is blank, an email address, or holds characters nobody sees. This one has no code: only the person reads it, on that page, and it says that the Developer has to fix the name, in Zitadel;
- its Person may not view the Site, for one of the [reasons](#who-may-do-what) access gives. Someone with no Site at all, as at a first login, is told that they have no Sites yet.

A Person is found by the issuer and the subject of their account, never by name or address. The first login of an account creates its Person, with no access, and history records that they did it themselves. Each later login gives the Person the account's name of the day.

Zitadel needs one organization for the accounts of Edity's people, and a web application with the PKCE authentication method, so with no client secret, whose redirect URIs list `https://<hostname>/_edity/api/auth/callback` for each hostname of each Site. It needs no role and no service user.

A session is the `edity_session` cookie, `HttpOnly` and `SameSite=Strict` on `/_edity/api`, for 30 days, encrypted and authenticated with `EDITY_SESSION_KEY`. It holds the format and purpose of the session, a random ID, the Site, the Person and their account, and when they logged in: who it is, and nothing about what they may do. A cookie of another format or purpose is no session. The `edity=1` marker lives as long and tells the page's inline check to load the Editor. The server stores no session, so:

- A session survives a restart, as long as the key stays the same. Changing the key logs every Client out.
- A session is checked against its Site, so one Site's cookie is worth nothing on another.
- Logging out clears the browser's cookies. A session that was copied still lasts until it expires, or until `session_epoch` of its Person moves on, which ends all of theirs.
- A session gives no access by itself. Each request reads in the database whether the account is still its Person's, and what they may do now, so access that was removed stops the next one with a 403. The session stays, and works again if the access comes back.
- Logging out leaves Zitadel's own session alone. It can't log the browser back in, because every login asks for credentials.

Every API call refuses another origin (A4), except the two addresses the browser navigates to: the callback and the page to continue from. `POST` must carry an `Origin` that is one of the Site's. `GET` may carry none, unless `Sec-Fetch-Site` says it comes from another origin, as a browser's `<img>` request from another page does. On a Site's real hostnames the `Origin` must be on the port the request came to. On a loopback hostname any port counts, as the Site's dev server has its own.

### A page to continue from

`GET /_edity/api/continue` is for someone who ends up with nowhere to go, such as after going back to a login that is already finished. It offers to continue as whoever is logged in, to use another account and to log out. With no session it offers to log in, and when the server or the database gives no answer it says so and offers to try again or to log out, which needs no database. A login that doesn't work out is answered with the same page, which says first what went wrong. It is the address to give Zitadel as the default redirect of the organization of Edity's people.

- It is under `/_edity/api/` because that is where a Site's hostname already sends requests to the server. Any other path under `/_edity/` but `/_edity/login` is a file of the Site.
- The server doesn't look at the session to write it, since a browser that arrives from another site leaves a `SameSite=Strict` cookie out. The page's script asks `GET /_edity/api/session` instead, which is a call from the Site itself.
- It leads only to a path of the Site, given in `return` as for a login, and never starts a login by itself.
- Its script and style are in the page, and its content security policy allows those two and nothing else. The tests run the script with Node, without a browser.

## Publish

A Publish reads the page's content (`src/content/<page>.json`), its generated Field definitions (`src/content/<page>.schema.json`) and `package.json` from the Site repository at `main` HEAD, as the `edity-publisher` GitHub App. A Change whose stored value is not its `before`, or whose Field or Item is gone, is a Conflict, unless the stored value is its `after` already: that Change is already published, whatever its `before`, and has nothing to commit. The others merge, and the content they make must pass the Field definitions as a whole, Fields no Change touched included. The commit goes on top of that exact HEAD through GraphQL's `createCommitOnBranch`: it holds the content file and `package.json` with its patch bumped, and nothing else. If `main` moved in the meantime, the Publish reads it again and starts over, and gives up after three attempts.

When every Change is already published, as when a Client publishes again a Draft whose answer they missed, the Publish commits nothing and answers with the page's last Publish, the newest of the App's commits on `main` that changed the page's content, so that the Editor follows its progress. When the App made none, the Changes are answered as though none were already published.

Publishing takes the Permission `publish`, and those of every kind of Field the Changes write, all through one Organization. The server asks twice: once the request is validated, before it takes from the rate limit, and just before it commits, when it has read the kinds from the page's Field definitions. For a List they include every kind inside its Items. Text, numbers and Lists take `edit`. A List with a kind this server knows no Permission for inside is refused, as `permission_denied`. A Change straight to such a Field is a violation, answered 422, as for any path that can't be edited. A refusal at the second answer has taken from the rate limit, since finding the kinds costs the calls to GitHub the limit is there for.

- Access removed before the second answer stops the Publish. After it the Publish is running, and finishes, even if it has to start over on a newer `main`.
- If the database can't answer, the Publish commits nothing and answers 503, and the session stays.

The content file is written as Prettier formats JSON, keeping its keys' order and every value no Change touched, so that the Site's `prettier --check` passes (see [Content files and Prettier](#content-files-and-prettier)).

Each Site may publish ten times at once, and thirty times an hour after that.

### Who published

Edity's database says who made each Publish, and for which Organization. Git says neither: the commit message ends with `Edity-Publication: <identifier>`, a random identifier of the attempt. Older commits have the Client's name there, in `Edity-Client`, and are still read.

- Before it asks GitHub for a commit, the server records the attempt and its event: the Person, the Organization they publish for, the Site, the version and the commit it goes on. If the database doesn't take it, GitHub isn't asked and the answer is 503. Each try is a new attempt with a new identifier. A Publish with nothing to commit records none, because the commit it answers with may be someone else's.
- When GitHub answers, the attempt is linked to its commit, or ended. If the database can't take that, the Publish is made all the same.
- When GitHub's answer is lost, the attempt stays open, and the server looks for its commit: at once, before it tries again, and every 5 minutes from when it starts. While that search fails, the Publish doesn't try again, and it answers that GitHub did not tell rather than that nothing was published. It reads every commit made on `main` since the one the attempt was to go on. A commit counts only if it carries the identifier, goes on that one, and was made and signed by GitHub itself for the App. One with the same content doesn't count, and neither does an identifier written by hand or a commit someone amended.
- An attempt never ends because of its age. It ends without a commit once `main` has moved on from the commit it was to go on, nothing on `main` carries its identifier, and nobody force pushed, deleted or created `main` since 5 minutes before it started: GitHub can't make that commit any more, and would show it if it had. The 5 minutes allow for two clocks that differ. Two looks have to find this.

Each time it looks, the server logs `publish attempt open`, a warning, for each attempt still open, with its `site`, `publication`, `started`, `open_minutes` and the `reason`. It leaves out those that started less than two minutes ago. If it can't read them, it logs the error `open publish attempts not read`. An attempt stays open while `main` doesn't move, which the next Publish or push ends, and for good when someone rewrote `main` after it started, or up to 5 minutes before, because the rewrite could have taken its commit away. The server then never guesses.

`edity-server who`, as `edity_command`, answers from those records:

| To ask who made | Command |
| --- | --- |
| A commit, by its full sha | `who -commit 4bc931076ac8583bd8905a4c508c987877afc09d` |
| A commit that isn't linked, and why it isn't | `who -commit … -publication …`, with the identifier of its trailer |
| An attempt, whether or not it made a commit | `who -publication …` |

It prints the IDs of the Person and the Organization, which `show` explains, and no name. Without a record, as after a restore, it says `unknown publisher` and why. Anyone can write an identifier in a commit of their own, so ask with `-commit`: the identifier alone tells whose attempt it was, not who made the commit you saw it in. `who` exits with 0 for an unknown publisher as well, and with 1 when there is no answer.

## Who may do what

Edity keeps its own record of who may do what on which Site, in a PostgreSQL 18 database that belongs to this server. Its [spec](https://github.com/RMYPG/edity/blob/main/.scratch/edity-access/spec.md) says what an Organization, a Member, a Grant and a Permission cap are. Nothing else decides: no role in Zitadel counts, and without an answer from the database the answer is no.

`internal/access` is the only code that reads or changes it. `Check` tells whether an Actor may do something on a Site, why not, and for which Organization. `CheckAll` answers for all they may do on one Site at once. `Sites` lists the Sites they may do something on. `SignIn` finds or creates the Person who logs in. Each reads the database afresh, and an error means the database gave no answer: that is a 503, never a yes.

| Permission | Needed for |
| --- | --- |
| `view` | Logging in to the Site, and following a Publish |
| `edit` | `GET /_edity/api/session`, which the Editor asks before it starts, and every Change in a Publish |
| `publish` | Publishing |

The API answers a refusal with a 403 and its reason as JSON, `{"reason": "no_access"}`. The login callback, which the browser shows as a page, says it in words instead, with the code in brackets for the Developer. The reasons, the first that applies in this order, are:

| Reason | Means |
| --- | --- |
| `paused` | A pause is all that stops this person |
| `permission_denied` | They have access, but not for this |
| `expired` | Their access ended on its date |
| `no_access` | They have none: removed, never given, or the Site or the Organization is closed |

A client accepts reasons it doesn't know, since a newer server may add some.

`GET /_edity/api/session` answers 200 only to someone who may edit, with their `permissions` now and, when they may not publish, the `reason`. So the Editor tells whoever may edit but not publish before they start. `publish` is among them only if they could publish what they edit: someone who holds `edit` for one Organization and `publish` for another can't. Whoever may view the Site but not edit it gets a 403 like any other refusal, `permission_denied`: the Editor has nothing to offer them, and an earlier Editor, which doesn't read `permissions`, then doesn't open for them either. This route's 403 has the Client's `locale` besides the reason, since the Editor has no session to take its language from.

The commands are subcommands of the same binary, each in a file of its own in `cmd/edity-server`. They read `EDITY_DATABASE_URL`, a `postgres://` URL with the role to connect as. It needs `sslmode=verify-full`, unless the database is on the same machine. All but `who` read `EDITY_ZITADEL_ISSUER` too: an account is an issuer and a subject. Each prints its answer as JSON, and `-h` lists its flags.

- `edity-server setup`, as `edity_command`, creates an Organization with its first Administrator, its Site and their Grant, or nothing at all. It starts with the Developer's own Person, who the history says did it, and asks for a reason.
- `edity-server check`, as `edity_command`, tells whether a Person may `view`, `edit` or `publish` on a Site. It exits with 0 for a no as well, and with 1 when there is no answer.
- `edity-server who`, as `edity_command`, tells who made a Publish's commit (see [Who published](#who-published)).

### Managing access

Until there are screens, the Developer manages access with these commands, as `edity_command`. Nobody changes it with SQL by hand: that would leave no event and no reason. In the examples, `$ID` is the Organization's ID, which `setup` and `show` print, and `-subject` the ID of a Person's account at `EDITY_ZITADEL_ISSUER`. Every command but `show` also takes `-developer-subject`, your own account, and `-reason`, left out here. Names and addresses don't belong in a reason.

| To | Command |
| --- | --- |
| Give Permissions, on some Sites or all, for good or until a date | `grant -organization $ID -subject 123 -sites shop,bakery -permissions view,edit`<br>`grant -organization $ID -subject 123 -name Carmen -all-sites -permissions publish -until 2027-01-31T18:00:00+01:00` |
| Remove them | `revoke -organization $ID -subject 123 -sites shop -permissions publish`<br>`revoke -organization $ID -subject 123 -all-sites -permissions all`<br>`revoke -organization $ID -subject 123 -grant $GRANT -permissions all` |
| Take someone out of an Organization | `remove -organization $ID -subject 123` |
| Appoint an Administrator | `appoint -organization $ID -subject 123` |
| Pause or resume a Site or an Organization | `pause -site shop`, `resume -organization $ID` |
| Pause every Organization | `pause -all-organizations` |
| Rename a Site's address name | `rename -site shop -to boutique` |
| Erase a Person | `erase -subject 123` |
| Give an Administrator to an Organization that has none left | `recover -organization $ID -subject 123` |
| See Organizations, Sites, Members and Grants, or what one Person has | `show`, `show -organization $ID`, `show -subject 123` |

- A flag given twice is refused, and nothing is done: several Sites or Permissions go in one flag, with commas.
- A command does all of its work or none, and the changes of access run one at a time. When the database doesn't confirm a change, the command says that it can't tell: look with `show` before trying again.
- The answer lists the events the command left and, when it was about a Person, what access they have now. It names nobody, because logs would outlive an erased Person. `show` does print the names of Organizations and, unless it is about one Person, the IDs of their Members' accounts, so don't keep its output in logs.
- `grant` makes the Person a Member if they aren't one, and `grant`, `appoint` and `recover` create the Person if `-name` says what to call them. Grants add up. What a Collaborator's Person was given beyond the Owner's cap is listed under `limited_by_owner`.
- `revoke -sites` takes from the Grants on those Sites, and `-all-sites` from those on all Sites, so the other kind can still allow the same: the answer shows it. The Person stays a Member.
- An Organization keeps at least one Administrator who is enabled and wasn't erased. To replace the last one, `appoint` the next and then `remove` them. `recover` is for an Organization that has none left, and makes the ones who can't act plain Members.
- `erase` can't be undone. Delete the Person's account in Zitadel first: whoever signs in with it later is someone new to Edity, without access.
- After restoring the database, nothing in it tells what changed since the backup: access removed since then is back, and a pause made since then is gone. Before the server starts, run `pause -all-organizations`, whose answer lists the Organizations it paused and not those that were paused already. A pause doesn't stop viewing, so also before the server starts, repeat the removals, the erasures and the pauses of Sites you know of. Then `resume` each Organization once its Administrator has confirmed what `show -organization` lists, but not one you had paused for another reason.

## Migrations

The tables of the database are SQL files in `internal/database/migrations`. [`RMYPG/migrate`](https://github.com/RMYPG/migrate) applies those the database doesn't have yet, in order, each in a transaction of its own. `go.mod` names its version, and the tests make their databases with the same one. The check of a pull request, in `.github/workflows/migrations.yml`, names it by its commit, so a new version goes in both. The image has it as `/migrate`, with the files of the same commit in `/migrations`, for the platform to run as `edity_owner` before a new version of the server starts. It reads the database's address from `DATABASE_URL`, not `EDITY_DATABASE_URL`. On a database of your own:

```bash
DATABASE_URL='postgres://edity_owner@localhost/edity' mise exec -- go tool migrate -dir internal/database/migrations
```

It can run twice at once, and with nothing to do. It refuses to run as anyone but the database's owner, and when an applied file has changed since. A statement gives up after 5 seconds of waiting for a lock (`-lock-timeout`) or 5 minutes of work (`-statement-timeout`): its file is then rolled back, and can run again. An older image leaves a newer database as it is. What was applied is in `goose_db_version` and `migration_digest`, which neither the server nor the commands can read or change.

Whoever creates the database creates three roles first: `edity_owner`, which owns it, `edity_runtime`, which the server connects as, and `edity_command`, for the commands. If one is missing, the run stops at the first file that names it, and goes on from there once the role exists. The migrations give the last two their rights: the server and the commands can connect, and add to the history and to the names of Sites, but never change them. Where CloudNativePG 1.31 or later created the database, no other role can connect but a superuser and the role of the operator's own metrics, which needs that right too. The right to connect belongs to the database and not to its tables, so a plain `pg_dump` of the tables leaves it out: whoever loads one into a new database grants it again.

To add a migration:

1. Add the file with the next number, `0004_<name>.sql`. Its first line is `-- +goose Up`, and a statement with semicolons inside, such as a `DO` block or a function, goes between `-- +goose StatementBegin` and `-- +goose StatementEnd`.
2. Only add: tables, rows, nullable columns or rights. The previous image then still runs on the new tables, and refuses what it doesn't know. To take something back, write another migration.
3. Give `edity_runtime` and `edity_command` their rights on a new table in the same file, and list them in `internal/database/database_test.go`, which fails for a table without them. The same tests compare the tables with the approved ones, `internal/database/testdata/tables.sql`, a copy of the `edity` repository's.
4. Add a test with rows like the real ones if the migration changes rows: neither the check nor the other tests have any.

A migration never changes once it is on `main`, not even its comments. The `Migrations` workflow checks each pull request against the branch it goes to, and refuses:

- a released file that was changed, renamed or deleted;
- a gap in the numbers, or one used twice, a name of another form, a `Down` part, and a file that ends its own transaction;
- SQL that stops or breaks the server that is still running, such as dropping a column or a plain index on a table in use. When it is safe, say why above the statement, and then `-- squawk-ignore <rule>`;
- files that don't run on PostgreSQL 18 as `edity_owner`, first the released ones and then the new ones.

It doesn't notice a `DELETE` or `UPDATE` without `WHERE`, a right given to `PUBLIC`, or a `SECURITY DEFINER` function, nor a change to the workflow itself: look for those in the review.

## Content files and Prettier

A Site's CI runs `prettier --check`, so a content file the server writes has to be the one Prettier would write, or the Publish fails in CI (N3). The server does not run Prettier: `internal/content/format.go` ports what Prettier 3.9 does with a JSON file under its default options. It keeps a line break after each object's opening brace, puts a List on one line when it fits in 80 columns and else an Item per line, or as many numbers per line as fit, indents by 2 spaces and ends lines with `\n`. It measures a line as Prettier does, with Prettier's `getStringWidth` and its tables of emoji and East Asian wide characters, generated into `internal/content/emoji.go`.

So for `src/content/*.json` a Site keeps:

- **Prettier's defaults for JSON**: `printWidth` 80, `tabWidth` 2, `useTabs` false, `endOfLine` `lf`, `objectWrap` `preserve`, and the `json` parser Prettier picks for a `.json` file. No option in the Site's Prettier config, no `overrides` entry that matches those files, and no `.editorconfig` section that does (`indent_style`, `indent_size`, `tab_width`, `max_line_length`, `end_of_line`, which Prettier reads too) may set them otherwise.
- **Prettier 3.x, at the minor the tables come from**: 3.9 today, `prettierVersion` in `emoji.go`. Another minor can measure a line differently, as when it updates its emoji.

The Site's build checks both: `@edity/astro`'s page loader fails when the Site's Prettier is another minor than `serverPrettier` in its `src/prettier.ts`, or would format a page's content file with other values of those options. The two repositories are coupled there, so a change to what this server writes moves that check with it.

When the Sites move to another Prettier:

1. In an edity checkout whose `package.json` takes that Prettier, run `mise run deps`.
2. Run `mise run generate:emoji <edity>`. It fails if that Prettier's `getStringWidth` is no longer the function `internal/content/width.go` ports, which then has to be ported again.
3. Run `mise run record:prettier <edity>`, which records what that Prettier makes of the content tests' files, texts and numbers, and then `mise run test`, which checks `internal/content` against all of them.
4. In edity, set `serverPrettier` in `packages/astro/src/prettier.ts` to the new minor, so that the Sites' builds take that Prettier, and only it, once this server is released.

## Publish progress

`GET /_edity/api/publish/{sha}` works out how far a Publish has got from the Site repository on GitHub and, once it is released, from the platform's rollout status service, on each request, and stores nothing. Only a commit the App authored is a Publish's; any other sha gets 404.

- **validating** while the workflow runs that the commit's push started (`actions/runs?head_sha=…&event=push`) are under way, or before GitHub lists any. A run GitHub keeps `queued`, waiting for a runner, stays validating with no deadline: it starts once a runner is free, or the Developer cancels it, which fails the Publish.
- **releasing** once they all passed, until a Release contains the commit.
- **released** once the highest `vX.Y.Z` tag contains the commit (`compare/<sha>...<tag>`), the commit's own Release or a newer one, while the platform has not picked up its version or a newer one, and reports no failure. `release.yml` pushes the tag only once the image of that version exists. Tags only ever go on `main` with rising versions, so a tag older than the commit's `package.json` version is never compared.
- **deploying** once the platform's `target` is the commit's version or newer, while the Site runs an older one and the rollout has not failed.
- **live** once the Site runs the commit's version or a newer one, whatever else holds, as released wins over GitHub's failures.
- **failed** when a CI run of the push failed, or the commit's Release on Publish run did, or nothing came of it in time: no CI run 10 minutes after the commit, or no Release 30 minutes after CI passed while no Release on Publish run is under way, on a Site whose workflow names its runs (below). Any run under way may still release the commit, as a newer Release, so none may be. A newer Release that contains the commit still makes it released. Once released, it fails when the rollout of a `target` of its version or newer fails (`phase` is `failed`), when the platform reports a `reason` while its `target` is older than the commit's version and the Site runs a known version, as when the image scan of a live Site fails, or when the Site still runs an older version 60 minutes after the Release that first contained the commit was tagged: the commit's own, or the newer one that overtook it. Its time is the annotated tag's date, which `release.yml` sets as it tags, since it only pushes annotated tags. A lightweight tag has no date of its own, and its commit's is not when it was tagged, so it sets no deadline: only `phase` and `reason` can fail that Publish. The hour, like the `reason` while the `target` is older, counts only while the service knows the older version the Site runs. With `running` `null`, the Site is between two Pods, as when one restarts or the cluster recovers and the service answers `null` for both versions, whatever the `reason`: the service sets a discovery `reason`, such as a failing image scan, whatever the phase, so it can't tell a restart from a failure. A `running` tag that names no version, such as an image tagged `:hotfix` by hand, can't be compared with the Publish's version, so it counts as unknown, like `null`, and the same two exceptions apply. Rollout failures, first installs included, arrive as `phase` `failed` within minutes, and the platform's alerts cover an outage. A later rollout of that version or a newer one still makes it live. It is answered only once an issue tells the Developer (see below).

The rollout status service ([contract](https://github.com/RMYPG/site-status/blob/main/docs/contract.md)) belongs to the platform. The server asks it `GET <EDITY_SITE_STATUS_URL>/v1/sites/<id>/environments/production` by the Site's `id`, and reads `target`, the newest version the platform has picked up, `running`, the version the Site serves, `phase` and `reason`. A `null` version, or a tag that names no `vX.Y.Z` version, counts as older than every version, as the contract says, but a status without one of the four keys is not one: a missing key would read as an older version. Any other answer, a 404 or 503 from the service, or no answer within the request, is no answer: the progress answers 503, or 500 when the service is not configured for the Site, so the Editor asks again, and the 60 minutes can't fail a Publish without the service's answer. A Publish that is not released yet does not ask it.

A Release on Publish run is the commit's when it is titled `Release <sha>`, as the template names it, and was created after CI last started. A run's own `head_sha` is `main` HEAD when it started, which can be a newer Publish's commit, so it is not used, and neither are check runs, which mix every workflow's jobs on a sha. A cancelled run counts as one a newer run took the place of. Until a Site's workflow names its runs ([RMYPG/static-astro-site-template#15](https://github.com/RMYPG/static-astro-site-template/pull/15), [RMYPG/edity-sandbox#4](https://github.com/RMYPG/edity-sandbox/pull/4)), the commit is released by its tag alone, and no Release deadline applies: no run there tells whether the commit's own is still to come, so a slow Release would read failed, then released.

The App's rate limit is the installation's, 5,000 calls an hour shared by every Site. A request makes 4 calls, 5 while releasing, released or deploying, when it reads the tag's date. Each GET sends the ETag of GitHub's last answer to it, and GitHub does not count a call it answers 304, so a request that finds nothing new costs nothing, and requests for one commit within 5 seconds share one look, the rollout status service's answer included. The tests count it: an hour of polling one Publish every 5 seconds, from its push until it is live and on, makes about 2,950 calls, of which GitHub counts 18. The rollout status service is the platform's, and has no rate limit.

## Issues on the Site repository

The App opens GitHub issues on the Site repository to report to the Developer what they need to know, and stores nothing else.

- **A Publish that failed** (V6). The Editor tells the Client that their changes are saved, are not live yet, and that the Developer has been notified (P5), so the server answers `failed` only once an issue says what failed, for which Publish (its commit, version, page and the Fields and Lists it changed, but not who published it), with a link to the run, or, for a Release that did not go live, the rollout status service's `reason`, quoted as a code block with a line per signal. Until it is written, the progress answers 503, or 500 when GitHub refuses it, such as when the repository's Issues are turned off.
- **Commits that are not content** (V7). A Publish ships everything on `main` since the last Release. Once a Publish is answered, the server compares the highest `vX.Y.Z` tag with its commit, and reports each commit the App did not make that changes files outside `src/content/`, or more of `package.json` than its version. It never delays or fails the Publish: a failure to report them is logged, and the next Publish before the next Release reports them.

Each kind has one open issue at a time, which the App opened and which a hidden marker in its body names. Every failure, and every Publish that ships more such commits, is a comment on it. The body lists, in another hidden marker, what the issue told: a failed run by its ID and attempt, so a run run again that fails again is told again, a missed deadline by the commit, or a Release that did not go live by the commit and how it failed: its rollout, the platform not picking it up, or the 60 minutes. A Publish whose rollout fails is told once, however many newer targets the failure carries over to. Failed Releases and failed rollouts share the issue, `Edity: a Publish is not live`, and its marker. A failure polled again, or by a server that restarted, is not told twice. One call finds the issues, the App's 30 updated last, closed ones too, and it costs nothing while they stay the same. Once the Developer closes the issue, what it told is not told again, and the next news opens a new issue.

The issue is opened when something asks for the progress of the failed Publish: the Editor, while the Client watches it, and a sweep, since a Client who closes the tab stops asking, and a rollout can fail after the Editor has stopped. Every 5 minutes, from when it starts, the server sweeps each Site in turn: it compares with `main` the tag production runs, as the rollout status service tells it, so that a Release whose rollout fails is swept too. When the service knows no version that runs, as when the Site has no Pod available, it compares the tag of the version a sweep last saw production run, while that is still one of the Site's tags. The server keeps that version for each Site in memory only, from its sweeps' answers, and nothing else reads it, so after the server restarts it starts over. With none kept, it compares the tag before the `target`, when the `target` is a Release older than the highest, so that the `target`'s own Publishes, whose rollout may be the one that failed, are swept, and otherwise the tag before the highest one, so that the last Release's own are; or it lists `main`'s commits when there is no tag before it. It compares the highest `vX.Y.Z` tag when the service does not answer, or names a tag GitHub has not, and lists `main`'s commits while there is no Release. It asks the progress of each of the App's commits since, its newest 10, as a request would, so that the same checks keep a failure from being told twice. With no answer from the service, a sweep still reports what GitHub tells, and logs the service's error. A sweep stores nothing but that last version seen running, in memory, logs one line per Site, and stops when the server does.

The sweeps cost the rate limit little next to the Editor's polling. The tests count them (`TestSweepingStaysWithinTheRateLimit`): a Site with nothing since its last Release makes 2 calls a sweep, 25 an hour, of which GitHub counts 5, the first answers and the same again once the token is replaced. A Site whose Publish stays under way all hour, or whose Release production does not run all hour, makes 7 calls a sweep, 85 an hour, of which GitHub counts 13. Twenty Sites, each with a Publish under way, would cost some 260 of the 5,000 calls an hour every Site shares.

## API

[`api/openapi.yaml`](api/openapi.yaml) describes the server's HTTP API in OpenAPI 3.1: every route the Editor and the browser call on a Site's origin, every status each one answers, and every body. It is the contract between the server and the Editor.

- The `edity` repository generates the Editor's API client from it, fetched at a pinned commit of this repository's `main`: `https://raw.githubusercontent.com/RMYPG/edity-server/<commit>/api/openapi.yaml`. It is one file with no references to others, so that fetch is the whole contract, and a commit's file never changes.
- The handlers' tests check their requests and responses against it. Wrap the server in `apitest.Handler` (`internal/apitest`) in a test, and every response it gives must be one the file describes, every request the file does not allow must get a 4xx, and every route the file does not have must get 404 or 405.
- It is licensed under [MPL-2.0](api/LICENSE), not AGPL-3.0 like the rest of the server, because `@edity/astro` ships the API client generated from it.
- `mise run lint` lints it with [vacuum](https://quobix.com/vacuum/), with the rules in [`api/vacuum-ruleset.yaml`](api/vacuum-ruleset.yaml).

Sites built with an older Editor keep calling the server, so a change to the file keeps the calls of earlier Editors working.

## Image

CI builds a static binary on `gcr.io/distroless/static-debian13:nonroot` and starts it before anything is pushed. Pushes to `main` push it to `ghcr.io/rmypg/edity-server`, tagged `sha-<commit>` and `development`. When pushes to `main` arrive faster than CI runs, the commits in between are skipped, and `development` always ends on the latest one. It listens on port 8080 and runs as a non-root user. It also holds `/migrate` and the SQL files (see [Migrations](#migrations)), which CI compares with those of the commit.

## License

[AGPL-3.0](LICENSE), except [`api/openapi.yaml`](api/openapi.yaml), which is [MPL-2.0](api/LICENSE) like the edity packages: it is the contract the Editor's API client is generated from, and `@edity/astro` ships that client. The reasons are in [ADR-0006](https://github.com/RMYPG/edity/blob/main/docs/adr/0006-mpl-for-the-packages-agpl-for-the-server.md).
