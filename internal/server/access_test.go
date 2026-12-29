package server_test

import (
	"context"
	"crypto/aes"
	"crypto/cipher"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"
	"uuid"

	"github.com/RMYPG/edity-server/internal/access"
	"github.com/RMYPG/edity-server/internal/github"
	"github.com/RMYPG/edity-server/internal/publish"
	"github.com/RMYPG/edity-server/internal/server"
	"github.com/RMYPG/edity-server/internal/site"
)

// wantRefusal fails t unless rec is a login's 403 for reason: a page that says
// so in words, in each language, with the code in brackets.
func wantRefusal(t *testing.T, rec *httptest.ResponseRecorder, reason string) {
	t.Helper()
	code := ` [(]` + reason + `[)]</span>`
	if rec.Code != http.StatusForbidden || !strings.HasPrefix(rec.Header().Get("Content-Type"), "text/html") ||
		!regexp.MustCompile(`<p id="problem"><span lang="es">[A-Z][^()<]*[.]`+code+`<span lang="en">[A-Z][^()<]*[.]`+code+`</p>`).MatchString(rec.Body.String()) {
		t.Errorf("status = %d, want %d for %s: %s", rec.Code, http.StatusForbidden, reason, rec.Body)
	}
}

// wantAnswer fails t unless rec is the API's answer want names: a status, or a
// reason, which is a 403 with it in a field of its own.
func wantAnswer(t *testing.T, what string, rec *httptest.ResponseRecorder, want string) {
	t.Helper()
	got := fmt.Sprint(rec.Code)
	if rec.Code == http.StatusForbidden && rec.Header().Get("Content-Type") == "application/json" {
		var refusal struct{ Reason string }
		if err := json.Unmarshal(rec.Body.Bytes(), &refusal); err != nil {
			t.Fatal(err)
		}
		got = refusal.Reason
	}
	if got != want {
		t.Errorf("%s: got %s, want %s: %d %s", what, got, want, rec.Code, rec.Body)
	}
}

// Every way access can be, with what each step then answers: a new login, and
// the Editor's start, a Publish and its progress in a browser that logged in
// before.
func TestEachStepTakesItsOwnPermission(t *testing.T) {
	const (
		in, ok, accepted, signedOut = "303", "200", "202", "401"
		paused, denied              = "paused", "permission_denied"
		expired, none               = "expired", "no_access"
	)
	for name, c := range map[string]struct {
		change                         func(lt *loginTest)
		login, edit, publish, progress string
	}{
		"everything":       {func(*loginTest) {}, in, ok, accepted, ok},
		"view and edit":    {func(lt *loginTest) { lt.permit(access.View, access.Edit) }, in, ok, denied, ok},
		"view":             {func(lt *loginTest) { lt.permit(access.View) }, in, denied, denied, ok},
		"view and publish": {func(lt *loginTest) { lt.permit(access.View, access.Publish) }, in, denied, denied, ok},
		"edit and publish": {func(lt *loginTest) { lt.permit(access.Edit, access.Publish) }, denied, ok, accepted, denied},
		"nothing":          {func(lt *loginTest) { lt.permit() }, none, none, none, none},
		"until yesterday": {func(lt *loginTest) {
			lt.exec("UPDATE site_access SET given_at = now() - interval '1 year', ends_at = now() - interval '1 day'")
		}, expired, expired, expired, expired},
		"no Grant":           {func(lt *loginTest) { lt.exec("DELETE FROM site_access") }, none, none, none, none},
		"no longer a Member": {func(lt *loginTest) { lt.exec("DELETE FROM member WHERE id = $1", lt.sandbox.MemberID) }, none, none, none, none},
		"the Site paused":    {func(lt *loginTest) { lt.exec("UPDATE site SET paused_at = now()") }, in, paused, paused, ok},
		"the Owner paused":   {func(lt *loginTest) { lt.exec("UPDATE organization SET paused_at = now()") }, in, paused, paused, ok},
		"the Site retired":   {func(lt *loginTest) { lt.exec("UPDATE site SET retired_at = now()") }, none, none, none, none},
		"the Owner closed":   {func(lt *loginTest) { lt.exec("UPDATE organization SET closed_at = now()") }, none, none, none, none},
		"the Person disabled": {func(lt *loginTest) {
			lt.exec("UPDATE actor SET disabled = true WHERE id = $1", lt.sandbox.AdministratorID)
		}, none, none, none, none},
		"the Person erased": {func(lt *loginTest) {
			lt.exec("UPDATE person SET display_name = NULL, deleted_at = now() WHERE id = $1", lt.sandbox.AdministratorID)
		}, none, none, none, none},
		"signed out everywhere": {func(lt *loginTest) { lt.exec("UPDATE person SET session_epoch = session_epoch + 1") }, in, signedOut, signedOut, signedOut},
		"another Person's account": {func(lt *loginTest) {
			lt.exec("UPDATE identity_account SET person_id = $1 WHERE person_id = $2", lt.sandbox.DeveloperID, lt.sandbox.AdministratorID)
		}, none, signedOut, signedOut, signedOut},
	} {
		t.Run(name, func(t *testing.T) {
			lt := newLoginTest(t)
			b := lt.loggedIn()
			c.change(lt)

			wantAnswer(t, "the Editor's start", b.session(), c.edit)
			wantAnswer(t, "a Publish", b.publish(), c.publish)
			wantAnswer(t, "its progress", b.progress(), c.progress)
			if got, want := lt.published.calls(), strings.Count(c.publish, accepted); got != want {
				t.Errorf("published %d times, want %d", got, want)
			}
			other := lt.browser("sandbox.example.com")
			rec := other.logIn(ana, "/_edity/login")
			if c.login == in {
				wantAnswer(t, "a new login", rec, in)
			} else {
				wantRefusal(t, rec, c.login)
			}
			if told := strings.Contains(rec.Body.String(), "no Sites yet"); told != (c.login == none) {
				t.Errorf("a new login: told they have no Sites yet = %t: %s", told, rec.Body)
			}
			if c.login != in {
				noSession(t, rec)
				wantAnswer(t, "the Editor's start after it", other.session(), signedOut)
			}
		})
	}
}

// What the Editor learns before it starts: what they may do, and why they may
// not publish. Whoever may not edit is refused instead.
func TestTheSessionTellsWhatTheyMayDo(t *testing.T) {
	const who = `"name":"Ana García","locale":"es","site":"edity-sandbox"`
	for name, c := range map[string]struct {
		change func(lt *loginTest)
		status int
		body   string
	}{
		"everything": {func(*loginTest) {}, 200, `{` + who + `,"permissions":["view","edit","publish"]}`},
		"view and edit": {func(lt *loginTest) { lt.permit(access.View, access.Edit) }, 200,
			`{` + who + `,"permissions":["view","edit"],"reason":"permission_denied"}`},
		"edit": {func(lt *loginTest) { lt.permit(access.Edit) }, 200,
			`{` + who + `,"permissions":["edit"],"reason":"permission_denied"}`},
		// Their Publish would be refused, so it is not among what they may do.
		"edit for one Organization and publish for another": {func(lt *loginTest) {
			lt.permit(access.View, access.Edit)
			lt.collaborate(access.View, access.Publish)
		}, 200, `{` + who + `,"permissions":["view","edit"],"reason":"permission_denied"}`},
		"publish for an Organization that is paused": {func(lt *loginTest) {
			lt.permit(access.View, access.Edit)
			lt.collaborate(access.View, access.Edit, access.Publish)
			lt.exec("UPDATE organization SET paused_at = now() WHERE id = $1", lt.fisioindoor.OrganizationID)
		}, 200, `{` + who + `,"permissions":["view","edit"],"reason":"paused"}`},
		"view":             {func(lt *loginTest) { lt.permit(access.View) }, 403, `{"reason":"permission_denied","locale":"es"}`},
		"view and publish": {func(lt *loginTest) { lt.permit(access.View, access.Publish) }, 403, `{"reason":"permission_denied","locale":"es"}`},
		"the Site paused":  {func(lt *loginTest) { lt.exec("UPDATE site SET paused_at = now()") }, 403, `{"reason":"paused","locale":"es"}`},
		"nothing":          {func(lt *loginTest) { lt.permit() }, 403, `{"reason":"no_access","locale":"es"}`},
	} {
		t.Run(name, func(t *testing.T) {
			lt := newLoginTest(t)
			b := lt.loggedIn()
			c.change(lt)

			rec := b.session()

			if rec.Code != c.status || rec.Body.String() != c.body+"\n" {
				t.Errorf("got %d %s, want %d %s", rec.Code, rec.Body, c.status, c.body)
			}
			// It says what a Publish would then answer.
			may := strings.Contains(c.body, `"publish"`)
			if got := b.publish().Code == http.StatusAccepted; got != may {
				t.Errorf("they published = %t, after the session told them %t", got, may)
			}
		})
	}
}

// unanswered is a database that fails once it told who is asking.
type unanswered struct{}

func (unanswered) Check(context.Context, access.Actor, access.Action, access.Target) (access.Decision, error) {
	return access.Decision{}, errors.New("the database is gone")
}

func (unanswered) CheckAll(context.Context, access.Actor, uuid.UUID) (access.Decisions, error) {
	return access.Decisions{}, errors.New("the database is gone")
}

func TestNoAnswerAboutAccessIsNoRefusal(t *testing.T) {
	lt := newLoginTest(t)
	lt.deciding = unanswered{}
	lt.start()
	b := lt.loggedIn()

	wantAnswer(t, "the Editor's start", b.session(), "503")
	wantAnswer(t, "a Publish", b.publish(), "503")
	wantAnswer(t, "its progress", b.progress(), "503")
}

func TestAccessThatComesBackNeedsNoNewLogin(t *testing.T) {
	lt := newLoginTest(t)
	b := lt.loggedIn()
	lt.permit()
	for name, rec := range map[string]*httptest.ResponseRecorder{"session": b.session(), "publish": b.publish(), "progress": b.progress()} {
		wantAnswer(t, name, rec, "no_access")
		if len(rec.Result().Cookies()) > 0 {
			t.Errorf("%s: the refusal changes the cookies", name)
		}
	}

	lt.permit(access.View, access.Edit, access.Publish)

	wantAnswer(t, "a Publish", b.publish(), "202")
}

func TestSomeoneNewIsToldTheyHaveNoSitesYet(t *testing.T) {
	lt := newLoginTest(t)
	b := lt.browser("sandbox.example.com")

	rec := b.logIn(luis, "/_edity/login")

	wantRefusal(t, rec, "no_access")
	if !strings.Contains(rec.Body.String(), ">You have no Sites yet. ") {
		t.Errorf("the answer is %q, want it to say they have no Sites yet", rec.Body)
	}
	noSession(t, rec)
	if got := lt.count("SELECT count(*) FROM access_event WHERE action = 'person_created' AND actor_id = affected AND NOT developer"); got != 1 {
		t.Errorf("%d events of a Person who signed in for the first time, want 1", got)
	}

	// Someone with a Site is not told so at another's.
	rec = lt.browser("fisioindoor.example.com").logIn(ana, "/_edity/login")
	wantRefusal(t, rec, "no_access")
	if strings.Contains(rec.Body.String(), "no Sites yet") {
		t.Errorf("Ana, who has a Site, is told %q", rec.Body)
	}
}

func TestALoginWithoutAccessEndsTheSessionTheBrowserHad(t *testing.T) {
	lt := newLoginTest(t)
	b := lt.loggedIn()

	rec := b.logIn(luis, "/_edity/login")

	wantRefusal(t, rec, "no_access")
	sessionEnded(t, b, rec)
}

func TestASiteTheDatabaseDoesNotKnowLetsNobodyIn(t *testing.T) {
	lt := newLoginTest(t)
	b := lt.loggedIn()
	lt.exec("SET session_replication_role = replica")
	lt.exec("UPDATE site SET slug = 'other' WHERE slug = 'edity-sandbox'")
	lt.exec("UPDATE site_slug SET slug = 'other' WHERE slug = 'edity-sandbox'")

	wantAnswer(t, "the session", b.session(), "401")
	rec := b.logIn(ana, "/_edity/login")
	wantRefusal(t, rec, "no_access")
	if strings.Contains(rec.Body.String(), "no Sites yet") {
		t.Errorf("Ana, who has a Site, is told %q", rec.Body)
	}
}

func TestARoleInZitadelGivesNothing(t *testing.T) {
	lt := newLoginTest(t)
	lt.zitadel.EditUserInfo = func(claims map[string]any) {
		claims["urn:zitadel:iam:org:project:roles"] = map[string]map[string]string{
			"site:edity-sandbox": {peopleOrg: "edity.zitadel.example.com"},
		}
	}

	wantRefusal(t, lt.browser("sandbox.example.com").logIn(luis, "/_edity/login"), "no_access")
}

func TestAnUnconfirmedAddressIsRefused(t *testing.T) {
	for name, edit := range map[string]func(map[string]any){
		"not confirmed":        func(c map[string]any) { c["email_verified"] = false },
		"not told":             func(c map[string]any) { delete(c, "email_verified") },
		"no address":           func(c map[string]any) { delete(c, "email") },
		"the scope taken away": func(c map[string]any) { delete(c, "email"); delete(c, "email_verified") },
	} {
		t.Run(name, func(t *testing.T) {
			lt := newLoginTest(t)
			b := lt.loggedIn()
			lt.zitadel.EditUserInfo = edit

			rec := b.logIn(ana, "/_edity/login")

			wantRefusal(t, rec, "email_unverified")
			if !strings.Contains(rec.Body.String(), "email address is not confirmed") {
				t.Errorf("the answer is %q, want it to say so", rec.Body)
			}
			sessionEnded(t, b, rec)
		})
	}

	lt := newLoginTest(t)
	unconfirmed := luis
	unconfirmed.Unconfirmed = true
	wantRefusal(t, lt.browser("sandbox.example.com").logIn(unconfirmed, "/_edity/login"), "email_unverified")
	if got := lt.count("SELECT count(*) FROM identity_account WHERE subject = $1", luis.Subject); got != 0 {
		t.Error("an account with an unconfirmed address became a Person")
	}
}

func TestAPersonIsKnownByTheirAccountAndCalledAsZitadelCallsThem(t *testing.T) {
	lt := newLoginTest(t)
	name := func(b *browser) string {
		var answer struct{ Name string }
		if err := json.Unmarshal(b.session().Body.Bytes(), &answer); err != nil {
			t.Fatal(err)
		}
		return answer.Name
	}
	b := lt.loggedIn()
	if got := name(b); got != ana.Name {
		t.Errorf("name = %q, want %q", got, ana.Name)
	}

	renamed := ana
	renamed.Name, renamed.Email = "Ana Pérez", "another@example.com"
	other := lt.browser("sandbox.example.com")
	wantAnswer(t, "the renamed account", other.logIn(renamed, "/_edity/login"), "303")
	// The session from before has the new name too.
	if got := []string{name(b), name(other)}; got[0] != "Ana Pérez" || got[1] != "Ana Pérez" {
		t.Errorf("names = %q, want Ana Pérez twice", got)
	}

	// Ana's name and address, on an account that isn't hers.
	impostor := ana
	impostor.Subject = "9900"
	wantRefusal(t, lt.browser("sandbox.example.com").logIn(impostor, "/_edity/login"), "no_access")
}

func TestFirstLoginsOfOneAccountAtTheSameMomentAreOnePerson(t *testing.T) {
	lt := newLoginTest(t)
	browsers := make([]*browser, 3)
	callbacks := make([]string, len(browsers))
	for i := range browsers {
		browsers[i] = lt.browser("sandbox.example.com")
		callbacks[i] = lt.zitadel.LogIn(t, browsers[i].started(), luis)
	}
	// Nobody can add an account until every login has looked for this one.
	lt.exec("BEGIN; LOCK TABLE identity_account IN SHARE MODE")
	answers := make([]*httptest.ResponseRecorder, len(browsers))
	var all sync.WaitGroup
	for i, b := range browsers {
		all.Go(func() { answers[i] = b.get(callbacks[i]) })
	}
	const waiting = "SELECT count(*) FROM pg_locks WHERE NOT granted AND database = (SELECT oid FROM pg_database WHERE datname = current_database())"
	for deadline := time.Now().Add(4 * time.Second); lt.count(waiting) < len(browsers); time.Sleep(time.Millisecond) {
		if time.Now().After(deadline) {
			t.Error("the logins didn't all get as far as the database")
			break
		}
	}
	lt.exec("COMMIT")
	all.Wait()

	for _, rec := range answers {
		wantRefusal(t, rec, "no_access")
	}
	if got := lt.count("SELECT count(*) FROM identity_account WHERE subject = $1", luis.Subject); got != 1 {
		t.Errorf("%d accounts, want 1", got)
	}
}

// sealed writes a cookie as the server does, with its key.
func sealed(t *testing.T, name string, value any) string {
	t.Helper()
	plain, err := json.Marshal(value)
	if err != nil {
		t.Fatal(err)
	}
	return base64.RawURLEncoding.EncodeToString(aead(t).Seal(nil, nil, plain, []byte(name)))
}

func opened(t *testing.T, name, value string) (content map[string]any) {
	t.Helper()
	raw, err := base64.RawURLEncoding.DecodeString(value)
	if err != nil {
		t.Fatal(err)
	}
	plain, err := aead(t).Open(nil, nil, raw, []byte(name))
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(plain, &content); err != nil {
		t.Fatal(err)
	}
	return content
}

func aead(t *testing.T) cipher.AEAD {
	t.Helper()
	block, err := aes.NewCipher(sessionKey)
	if err != nil {
		t.Fatal(err)
	}
	a, err := cipher.NewGCMWithRandomNonce(block)
	if err != nil {
		t.Fatal(err)
	}
	return a
}

func TestOnlyASessionOfThisFormatAndPurposeCounts(t *testing.T) {
	lt := newLoginTest(t)
	b := lt.loggedIn()
	current := opened(t, "edity_session", jarCookie(t, b, "/_edity/api", "edity_session"))
	with := func(key string, value any) map[string]any {
		changed := maps.Clone(current)
		if value == nil {
			delete(changed, key)
		} else {
			changed[key] = value
		}
		return changed
	}
	for name, c := range map[string]struct {
		content map[string]any
		want    string
	}{
		"as the server wrote it": {current, "200"},
		"the previous format": {map[string]any{
			"site": "edity-sandbox", "subject": ana.Subject, "name": ana.Name, "locale": "es", "expires": lt.now.Add(time.Hour),
		}, "401"},
		"an older format":   {with("format", 1), "401"},
		"a newer format":    {with("format", 3), "401"},
		"no format":         {with("format", nil), "401"},
		"another purpose":   {with("purpose", "support"), "401"},
		"no purpose":        {with("purpose", nil), "401"},
		"no Person":         {with("person", nil), "401"},
		"another Person":    {with("person", lt.sandbox.DeveloperID), "401"},
		"no account":        {with("account", nil), "401"},
		"another epoch":     {with("epoch", 7), "401"},
		"no Site":           {with("site", nil), "401"},
		"no end":            {with("expires", nil), "401"},
		"ended a while ago": {with("expires", lt.now.Add(-time.Second)), "401"},
	} {
		value := sealed(t, "edity_session", c.content)
		for what, ask := range map[string]func(*browser) *httptest.ResponseRecorder{
			"session": (*browser).session, "publish": (*browser).publish, "progress": (*browser).progress,
		} {
			want := c.want
			if want == "200" && what == "publish" {
				want = "202"
			}
			stranger := lt.browser("sandbox.example.com")
			stranger.jar.SetCookies(mustURL(t, "https://sandbox.example.com/_edity/api"), []*http.Cookie{{Name: "edity_session", Value: value, Path: "/_edity/api", Secure: true}})
			wantAnswer(t, name+", "+what, ask(stranger), want)
		}
	}
	// Sealed for another cookie.
	stranger := lt.browser("sandbox.example.com")
	stranger.jar.SetCookies(mustURL(t, "https://sandbox.example.com/_edity/api"),
		[]*http.Cookie{{Name: "edity_session", Value: sealed(t, "edity_login", current), Path: "/_edity/api", Secure: true}})
	wantAnswer(t, "sealed as a login's", stranger.session(), "401")
}

func TestWithoutItsDatabaseTheServerLetsNobodyInAndStaysUp(t *testing.T) {
	lt := newLoginTest(t)
	b, late, shared := lt.loggedIn(), lt.browser("sandbox.example.com"), lt.loggedIn()
	callback := lt.zitadel.LogIn(t, late.started(), ana)
	another := lt.zitadel.LogIn(t, shared.started(), luis)

	lt.database(false)

	rec := late.get(callback)
	wantAnswer(t, "finishing a login", rec, "503")
	noSession(t, rec)
	// Luis must not go on as Ana, who used his browser before.
	rec = shared.get(another)
	wantAnswer(t, "finishing a login after someone else's", rec, "503")
	sessionEnded(t, shared, rec)
	for name, rec := range map[string]*httptest.ResponseRecorder{"the Editor's start": b.session(), "a Publish": b.publish(), "its progress": b.progress()} {
		wantAnswer(t, name, rec, "503")
		if len(rec.Result().Cookies()) > 0 {
			t.Errorf("%s: the answer changes the cookies", name)
		}
	}
	if lt.published.calls() != 0 {
		t.Error("it published")
	}
	health := httptest.NewRecorder()
	lt.server.ServeHTTP(health, httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/healthz", nil))
	wantAnswer(t, "health", health, "200")
	gone := lt.loggedInWithout(b)
	wantAnswer(t, "logging out", gone.send(http.MethodPost, "/_edity/api/auth/logout", fromTheSite), "204")
	wantAnswer(t, "after logging out", gone.session(), "401")

	lt.database(true)

	wantAnswer(t, "a Publish once it is back", b.publish(), "202")
}

// loggedInWithout is another browser with b's session, for a server whose
// database is down.
func (lt *loginTest) loggedInWithout(b *browser) *browser {
	lt.t.Helper()
	other := lt.browser(b.host)
	u := mustURL(lt.t, "https://"+b.host+"/_edity/api")
	other.jar.SetCookies(u, []*http.Cookie{{Name: "edity_session", Value: jarCookie(lt.t, b, "/_edity/api", "edity_session"), Path: "/_edity/api", Secure: true}})
	return other
}

func TestAPublishIsAuthorizedUntilItStartsToCommit(t *testing.T) {
	t.Run("access removed while it reads the repository", func(t *testing.T) {
		lt := newLoginTest(t)
		b := lt.loggedIn()
		lt.published.reading = func() { lt.permit() }
		wantAnswer(t, "the Publish", b.publish(), "no_access")
		if lt.published.calls() != 0 {
			t.Error("it published")
		}
	})
	t.Run("the database gone while it reads the repository", func(t *testing.T) {
		lt := newLoginTest(t)
		b := lt.loggedIn()
		lt.published.reading = func() { lt.database(false) }
		wantAnswer(t, "the Publish", b.publish(), "503")
		if lt.published.calls() != 0 {
			t.Error("it published")
		}
	})
	t.Run("access removed once it commits", func(t *testing.T) {
		lt := newLoginTest(t)
		b := lt.loggedIn()
		lt.published.committing = func() { lt.permit() }
		wantAnswer(t, "the Publish already running", b.publish(), "202")
		wantAnswer(t, "the next one", b.publish(), "no_access")
		if lt.published.calls() != 1 {
			t.Errorf("published %d times, want once", lt.published.calls())
		}
	})
}

func TestARefusedPublishTakesNothingFromTheRateLimit(t *testing.T) {
	lt := newLoginTest(t)
	lt.limit = server.RateLimit{Burst: 1, Every: time.Hour}
	lt.start()
	b := lt.loggedIn()

	lt.permit(access.View, access.Edit)
	wantAnswer(t, "without publish", b.publish(), "permission_denied")
	lt.permit(access.View, access.Publish)
	wantAnswer(t, "without edit", b.publish(), "permission_denied")
	lt.database(false)
	wantAnswer(t, "without a database", b.publish(), "503")
	lt.database(true)

	lt.permit(access.View, access.Edit, access.Publish)
	wantAnswer(t, "with access", b.publish(), "202")
	wantAnswer(t, "the next one", b.publish(), "429")
	lt.permit()
	wantAnswer(t, "past the limit, without access", b.publish(), "no_access")
}

// repository is a Site repository in memory, whose main only a Publish moves.
type repository struct {
	files map[string]string
	made  int
	// committing runs before a commit is made.
	committing func()
}

func (r *repository) Head(context.Context, string) (string, error) { return commit, nil }

func (r *repository) File(_ context.Context, path, _ string) ([]byte, error) {
	if f, ok := r.files[path]; ok {
		return []byte(f), nil
	}
	return nil, github.ErrNotFound
}

func (r *repository) CreateCommit(context.Context, github.NewCommit) (string, error) {
	if r.committing != nil {
		r.committing()
	}
	r.made++
	return "4f9d2c1a7b3e8f60d5a9c2b1e7f40386a5d1c9e2", nil
}

func (r *repository) Since(context.Context, string, string) ([]github.GitCommit, error) {
	return nil, github.ErrNotAfter
}

func (r *repository) LastRewrite(context.Context, string) (time.Time, error) { return time.Time{}, nil }

func (r *repository) Commits(context.Context, string, string) ([]github.GitCommit, error) {
	return nil, nil
}

// Through the real Publisher, which finds the kinds in the page's schema.
func TestAPublishOfAKindOfFieldWithoutAPermissionIsRefused(t *testing.T) {
	const (
		list = `{"type": "array", "items": {"type": "object", "additionalProperties": false, "properties": {%s}}}`
		body = `{"page": "home", "changes": [{"path": "rows", "before": [{"name": "a"}], "after": [{"name": "b"}]}]}`
	)
	for name, c := range map[string]struct {
		properties, body, want string
		made                   int
	}{
		"kinds with a Permission": {`"name": {"type": "string"}`, body, "202", 1},
		"one without, inside a List": {
			`"name": {"type": "string"}, "shown": {"type": "boolean"}`, body, "permission_denied", 0,
		},
		"one without, by its path": {
			`"name": {"type": "string"}, "shown": {"type": "boolean"}`,
			`{"page": "home", "changes": [{"path": "rows.0.shown", "before": "a", "after": "b"}]}`, "422", 0,
		},
	} {
		t.Run(name, func(t *testing.T) {
			repo := &repository{files: map[string]string{
				"package.json":          `{"version": "1.0.0"}`,
				"src/content/home.json": `{"rows": [{"name": "a"}]}`,
				"src/content/home.schema.json": `{"$schema": "https://github.com/RMYPG/edity/contracts/v1/schema", "type": "object",
					"additionalProperties": false, "properties": {"rows": ` + fmt.Sprintf(list, c.properties) + `}}`,
			}}
			lt := newLoginTest(t)
			lt.publisher = lt.realPublisher(repo)
			lt.start()

			rec := lt.loggedIn().send(http.MethodPost, "/_edity/api/publish", publishing(c.body))

			wantAnswer(t, "the Publish", rec, c.want)
			if repo.made != c.made {
				t.Errorf("made %d commits, want %d", repo.made, c.made)
			}
		})
	}
}

func (lt *loginTest) realPublisher(repo *repository) *publish.Publisher {
	return publish.New(func(site.Repository) *repository { return repo },
		func(context.Context) (string, error) { return "bot", nil }, lt.people, slog.New(slog.DiscardHandler))
}

// From the browser to the record, through the real Publisher.
func TestAPublishIsRecordedAsTheClientsForTheirOrganization(t *testing.T) {
	const body = `{"page": "home", "changes": [{"path": "title", "before": "a", "after": "b"}]}`
	pageOf := func() *repository {
		return &repository{files: map[string]string{
			"package.json":          `{"version": "1.0.0"}`,
			"src/content/home.json": `{"title": "a"}`,
			"src/content/home.schema.json": `{"$schema": "https://github.com/RMYPG/edity/contracts/v1/schema", "type": "object",
				"additionalProperties": false, "properties": {"title": {"type": "string"}}}`,
		}}
	}
	const sha = "4f9d2c1a7b3e8f60d5a9c2b1e7f40386a5d1c9e2"

	t.Run("and stays theirs once they are erased", func(t *testing.T) {
		lt := newLoginTest(t)
		lt.publisher = lt.realPublisher(pageOf())
		lt.start()
		wantAnswer(t, "the Publish", lt.loggedIn().send(http.MethodPost, "/_edity/api/publish", publishing(body)), "202")

		account := func(subject string) access.Account {
			return access.Account{Issuer: lt.zitadel.Issuer(), Subject: subject}
		}
		// They were the only Administrator.
		if _, err := lt.people.Appoint(t.Context(), access.Order{Developer: account("1000"), Reason: "a test"}, lt.sandbox.OrganizationID, access.Account{Issuer: lt.zitadel.Issuer(), Subject: "2000", Name: "Nuria"}); err != nil {
			t.Fatal(err)
		}
		if _, err := lt.people.Erase(t.Context(), access.Order{Developer: account("1000"), Reason: "a test"}, account(ana.Subject)); err != nil {
			t.Fatal(err)
		}
		got, err := lt.people.AttemptOf(t.Context(), sha)
		if err != nil || got.Person != lt.sandbox.AdministratorID || got.Organization != lt.sandbox.OrganizationID || got.Site != "edity-sandbox" {
			t.Errorf("%s was made by %+v, %v, want ana for her Organization", sha, got, err)
		}
	})
	t.Run("also when the database goes away as it commits", func(t *testing.T) {
		lt := newLoginTest(t)
		repo := pageOf()
		repo.committing = func() { lt.database(false) }
		lt.publisher = lt.realPublisher(repo)
		lt.start()
		wantAnswer(t, "the Publish", lt.loggedIn().send(http.MethodPost, "/_edity/api/publish", publishing(body)), "202")
		lt.database(true)
		if open, err := lt.people.OpenAttempts(t.Context(), 0); err != nil || len(open) != 1 {
			t.Errorf("the open attempts are %+v, %v, want the one to link later", open, err)
		}
	})
}
