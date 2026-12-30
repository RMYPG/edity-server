package server_test

import (
	"bytes"
	"crypto/sha256"
	_ "embed"
	"encoding/base64"
	"encoding/json"
	"html"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os/exec"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/RMYPG/edity-server/internal/access"
)

const continuePath = "/_edity/api/continue"

// Embedded, so that go test runs again once it changes.
//
//go:embed testdata/continue.mjs
var continueRunner string

// links are where the links of a page lead, by their ids.
func links(t *testing.T, page string) map[string]string {
	t.Helper()
	found := map[string]string{}
	for _, tag := range regexp.MustCompile(`<a [^>]*>`).FindAllString(page, -1) {
		id := regexp.MustCompile(` id="([^"]*)"`).FindStringSubmatch(tag)
		href := regexp.MustCompile(` href="([^"]*)"`).FindStringSubmatch(tag)
		if id == nil || href == nil {
			t.Fatalf("a link with no id or no href: %s", tag)
		}
		found[id[1]] = html.UnescapeString(href[1])
	}
	return found
}

// wantPage fails t unless rec is the page to continue from, with status and
// links that come back to the path back.
func wantPage(t *testing.T, rec *httptest.ResponseRecorder, status int, back string) {
	t.Helper()
	if rec.Code != status || rec.Header().Get("Content-Type") != "text/html; charset=utf-8" {
		t.Fatalf("got %d %s, want %d and a page: %s", rec.Code, rec.Header().Get("Content-Type"), status, rec.Body)
	}
	for id, target := range links(t, rec.Body.String()) {
		switch id {
		case "continue", "visit":
			// It is escaped as an address in HTML has to be.
			if got, err := url.PathUnescape(target); err != nil || got != back {
				t.Errorf("the link %s leads to %q, want %q", id, target, back)
			}
		case "sign-in", "another":
			u, err := url.Parse(target)
			if err != nil || u.Host != "" || u.Path != "/_edity/login" || u.Query().Get("return") != back {
				t.Errorf("the link %s leads to %q, want a login that returns to %q", id, target, back)
			}
		default:
			t.Errorf("a link %s, to %q", id, target)
		}
	}
	// It is for this browser alone, now, and for no other page to show.
	for name, want := range map[string]string{
		"Cache-Control": "no-store", "X-Robots-Tag": "noindex", "X-Frame-Options": "DENY", "X-Content-Type-Options": "nosniff",
		"Referrer-Policy": "strict-origin", "Location": "", "Refresh": "",
	} {
		if got := rec.Header().Get(name); got != want {
			t.Errorf("%s = %q, want %q", name, got, want)
		}
	}
}

func TestThePageIsTheSameWhoeverArrivesAndFromWhereverTheyDo(t *testing.T) {
	lt := newLoginTest(t)
	stranger := lt.browser("sandbox.example.com").get(continuePath)
	wantPage(t, stranger, http.StatusOK, "/")

	b := lt.loggedIn()
	for name, rec := range map[string]*httptest.ResponseRecorder{
		"with a session": b.get(continuePath),
		// A browser that comes from Zitadel leaves the session's Strict cookie
		// out, and it still has a session.
		"from another site": lt.browser("sandbox.example.com").send(http.MethodGet, continuePath, func(r *http.Request) {
			r.Header.Set("Sec-Fetch-Site", "cross-site")
			r.Header.Set("Sec-Fetch-Mode", "navigate")
			r.Header.Set("Referer", lt.zitadel.Issuer())
		}),
	} {
		wantPage(t, rec, http.StatusOK, "/")
		if rec.Body.String() != stranger.Body.String() {
			t.Errorf("%s: the page is another one", name)
		}
		if len(rec.Result().Cookies()) > 0 {
			t.Errorf("%s: the page changes the cookies", name)
		}
	}
	// The page's own call has the cookie, and the answer.
	wantAnswer(t, "the page's call", b.send(http.MethodGet, "/_edity/api/session", func(r *http.Request) {
		r.Header.Set("Sec-Fetch-Site", "same-origin")
	}), "200")
}

func TestThePageNeedsNeitherZitadelNorTheDatabase(t *testing.T) {
	lt := newLoginTest(t)
	lt.zitadel.Stop()
	lt.database(false)
	defer lt.database(true)

	wantPage(t, lt.browser("sandbox.example.com").get(continuePath), http.StatusOK, "/")
}

func TestThePageRunsNothingButItsOwnScript(t *testing.T) {
	lt := newLoginTest(t)
	rec := lt.browser("sandbox.example.com").get(continuePath)

	hash := func(element string) string {
		found := regexp.MustCompile(`(?s)<`+element+`>(.*?)</`+element+`>`).FindAllStringSubmatch(rec.Body.String(), -1)
		if len(found) != 1 {
			t.Fatalf("%d elements %s, want 1", len(found), element)
		}
		sum := sha256.Sum256([]byte(found[0][1]))
		return "'sha256-" + base64.StdEncoding.EncodeToString(sum[:]) + "'"
	}
	want := []string{
		"default-src 'none'", "script-src " + hash("script"), "style-src " + hash("style"), "connect-src 'self'",
		"base-uri 'none'", "form-action 'none'", "frame-ancestors 'none'",
	}
	if got := strings.Split(rec.Header().Get("Content-Security-Policy"), "; "); !slices.Equal(got, want) {
		t.Errorf("policy = %q, want %q", got, want)
	}
	if found := regexp.MustCompile(`(?i)<[^>]* (on\w+|style)=|http-equiv|javascript:`).FindString(rec.Body.String()); found != "" {
		t.Errorf("the page has %s, which the policy stops or could start a login", found)
	}
}

func TestThePageLeadsOnlyToAPathOnTheSite(t *testing.T) {
	for value, want := range returns {
		t.Run(value, func(t *testing.T) {
			lt := newLoginTest(t)
			wantPage(t, lt.browser("sandbox.example.com").get(continuePath+"?return="+url.QueryEscape(value)), http.StatusOK, want)
		})
	}
}

// A run is what continue.mjs prints.
type run struct {
	Steps          []step
	Focused, Calls []string
}

// visible is what each step shows.
func (r run) visible() []string {
	var all []string
	for _, step := range r.Steps {
		all = append(all, step.Visible)
	}
	return all
}

// A late answer comes after the next click.
type late struct{ *httptest.ResponseRecorder }

type step struct{ Language, Name, Visible string }

// open runs the page's script. Its calls get answers, in their order: a
// recorded answer of the server, nil when it can't be reached, or "never".
// The clicks are what continue.mjs takes.
func open(t *testing.T, page *httptest.ResponseRecorder, languages []string, answers []any, clicks ...string) run {
	t.Helper()
	given := []any{}
	for _, answer := range answers {
		if rec, ok := answer.(*httptest.ResponseRecorder); ok {
			answer = map[string]any{"status": rec.Code, "body": rec.Body.String()}
		}
		if l, ok := answer.(late); ok {
			answer = map[string]any{"status": l.Code, "body": l.Body.String(), "late": true}
		}
		given = append(given, answer)
	}
	in, err := json.Marshal(map[string]any{
		"page": page.Body.String(), "languages": languages, "answers": given, "clicks": append([]string{}, clicks...),
	})
	if err != nil {
		t.Fatal(err)
	}
	var stderr bytes.Buffer
	cmd := exec.CommandContext(t.Context(), "node", "--input-type=module", "--eval", continueRunner)
	cmd.Stdin, cmd.Stderr = bytes.NewReader(in), &stderr
	out, err := cmd.Output()
	if err != nil {
		t.Fatalf("running the page's script: %v\n%s", err, stderr.String())
	}
	var got run
	if err := json.Unmarshal(out, &got); err != nil {
		t.Fatal(err)
	}
	return got
}

const (
	askedOnce = "GET /_edity/api/session"
	english   = "en"
)

// What the page shows for each answer the server really gives to its call.
func TestThePageSaysWhatBecameOfTheSession(t *testing.T) {
	const refused = " ask visit another sign-out"
	for name, c := range map[string]struct {
		change func(lt *loginTest)
		want   step
	}{
		"a session":     {func(*loginTest) {}, step{"es", "Ana García", "signed-in continue another sign-out"}},
		"no publishing": {func(lt *loginTest) { lt.permit(access.View, access.Edit) }, step{"es", "Ana García", "signed-in continue another sign-out"}},
		"no editing":    {func(lt *loginTest) { lt.permit(access.View) }, step{"es", "", "permission-denied" + refused}},
		"no access":     {func(lt *loginTest) { lt.permit() }, step{"es", "", "no-access" + refused}},
		"a paused Site": {func(lt *loginTest) { lt.exec("UPDATE site SET paused_at = now()") }, step{"es", "", "paused" + refused}},
		"an expired access": {func(lt *loginTest) {
			lt.exec("UPDATE site_access SET given_at = now() - interval '1 year', ends_at = now() - interval '1 day'")
		}, step{"es", "", "expired" + refused}},
		"an expired session": {func(lt *loginTest) { lt.now = lt.now.Add(30 * 24 * time.Hour) },
			step{english, "", "signed-out sign-in"}},
		"an ended session": {func(lt *loginTest) { lt.exec("UPDATE person SET session_epoch = session_epoch + 1") },
			step{english, "", "signed-out sign-in"}},
		"a database that is down": {func(lt *loginTest) { lt.database(false) }, step{english, "", "unavailable retry sign-out"}},
	} {
		t.Run(name, func(t *testing.T) {
			lt := newLoginTest(t)
			b := lt.loggedIn()
			c.change(lt)
			answer := b.session()

			got := open(t, b.get(continuePath), []string{"en-US"}, []any{answer})

			if got.Steps[0] != c.want {
				t.Errorf("shows %+v, want %+v, for %d %s", got.Steps[0], c.want, answer.Code, answer.Body)
			}
			// It asks once and stays: nothing of it starts a login.
			if !slices.Equal(got.Calls, []string{askedOnce}) {
				t.Errorf("it made the calls %q, want one for the session", got.Calls)
			}
			if got.Focused[0] != "" {
				t.Errorf("it takes the focus to %s, before anything is done", got.Focused[0])
			}
		})
	}
}

// answer is one the server of these tests doesn't give.
func answer(status int, body string) *httptest.ResponseRecorder {
	rec := httptest.NewRecorder()
	rec.WriteHeader(status)
	_, _ = rec.WriteString(body)
	return rec
}

func TestThePageNeverTakesNoAnswerForNoSession(t *testing.T) {
	lt := newLoginTest(t)
	b := lt.loggedIn()
	page := b.get(continuePath)
	for name, given := range map[string]any{
		"out of reach":         nil,
		"no answer in time":    "never",
		"a proxy's error":      answer(http.StatusBadGateway, "<html>Bad gateway</html>"),
		"a proxy's refusal":    answer(http.StatusForbidden, "<html>Blocked</html>"),
		"someone else's page":  answer(http.StatusOK, "<html>Welcome to the Wi-Fi</html>"),
		"someone else's JSON":  answer(http.StatusOK, `{"ok":true}`),
		"a refusal of its own": answer(http.StatusForbidden, `null`),
	} {
		t.Run(name, func(t *testing.T) {
			got := open(t, page, []string{"es-MX", "en"}, []any{given, b.session()}, "retry")

			want := []step{{"es", "", "unavailable retry sign-out"}, {"es", "Ana García", "signed-in continue another sign-out"}}
			if !slices.Equal(got.Steps, want) {
				t.Errorf("shows %+v, want %+v", got.Steps, want)
			}
			if got.Focused[1] != "continue" {
				t.Errorf("the focus is on %q, want the new main action", got.Focused[1])
			}
		})
	}
}

func TestThePageSpeaksAsTheEditorDoes(t *testing.T) {
	lt := newLoginTest(t)
	page := lt.browser("sandbox.example.com").get(continuePath)
	who := func(locale string) any {
		return answer(http.StatusOK, `{"name":"Ana","locale":"`+locale+`","site":"edity-sandbox","permissions":["edit"]}`)
	}
	for name, c := range map[string]struct {
		languages []string
		answer    any
		want      string
	}{
		"the session's, before the browser's": {[]string{"es"}, who("en-GB"), "en"},
		"the browser's, for another":          {[]string{"de", "es-MX", "en"}, who("fr"), "es"},
		"the browser's, with no session":      {[]string{"ES_es"}, answer(http.StatusUnauthorized, ""), "es"},
		"English for the rest":                {[]string{"de"}, answer(http.StatusUnauthorized, ""), "en"},
		"English with no language":            {[]string{}, nil, "en"},
	} {
		t.Run(name, func(t *testing.T) {
			if got := open(t, page, c.languages, []any{c.answer}).Steps[0].Language; got != c.want {
				t.Errorf("it speaks %s, want %s", got, c.want)
			}
		})
	}
}

func TestSigningOutOnThePage(t *testing.T) {
	const (
		signedIn  = "signed-in continue another sign-out"
		signedOut = "signed-out sign-in"
		asked, on = "GET /_edity/api/session", "POST /_edity/api/auth/logout"
	)
	lt := newLoginTest(t)
	b := lt.loggedIn()
	page, before := b.get(continuePath), b.session()
	logout := b.send(http.MethodPost, "/_edity/api/auth/logout", fromTheSite)
	after := b.session()
	wantAnswer(t, "the session afterwards", after, "401")
	// As from another tab that still shows the session.
	wantAnswer(t, "signing out twice", b.send(http.MethodPost, "/_edity/api/auth/logout", fromTheSite), "204")
	failed := answer(http.StatusForbidden, "no")

	for name, c := range map[string]struct {
		logout, then any
		want, focus  string
	}{
		"it works":                       {logout, after, signedOut, "sign-in"},
		"it fails":                       {failed, before, "signed-in sign-out-failed continue another sign-out", "continue"},
		"it fails, and the server too":   {nil, nil, "unavailable sign-out-failed retry sign-out", "retry"},
		"it works, and the answer fails": {nil, after, signedOut, "sign-in"},
	} {
		t.Run(name, func(t *testing.T) {
			got := open(t, page, []string{"es"}, []any{before, c.logout, c.then}, "sign-out")

			if !slices.Equal(got.visible(), []string{signedIn, c.want}) {
				t.Errorf("shows %q, want %q and then %q", got.visible(), signedIn, c.want)
			}
			if got.Focused[1] != c.focus {
				t.Errorf("the focus is on %q, want the new main action, %s", got.Focused[1], c.focus)
			}
			if want := []string{asked, on, asked}; !slices.Equal(got.Calls, want) {
				t.Errorf("it made the calls %q, want %q", got.Calls, want)
			}
		})
	}
}

// The cookie outlives an outage of the database, so whoever has the device next
// would have the session. Logging out needs no database.
func TestSigningOutWhileTheSessionCannotBeChecked(t *testing.T) {
	const (
		unavailable = "unavailable retry sign-out"
		failure     = "unavailable sign-out-failed retry sign-out"
		signedOut   = "signed-out sign-in"
		on          = "POST /_edity/api/auth/logout"
	)
	lt := newLoginTest(t)
	b := lt.loggedIn()
	page := b.get(continuePath)
	lt.database(false)
	down := b.session()
	wantAnswer(t, "the session", down, "503")
	logout := b.send(http.MethodPost, "/_edity/api/auth/logout", fromTheSite)
	wantAnswer(t, "the logout", logout, "204")
	lt.database(true)
	after := b.session()
	wantAnswer(t, "the session afterwards", after, "401")

	for name, c := range map[string]struct {
		logout, then any
		want, focus  string
	}{
		"it works":                            {logout, after, signedOut, "sign-in"},
		"it works, and the outage goes on":    {logout, down, signedOut, "sign-in"},
		"it works, and the server is gone":    {logout, nil, signedOut, "sign-in"},
		"it fails":                            {answer(http.StatusBadGateway, "no"), down, failure, "retry"},
		"it is out of reach":                  {nil, down, failure, "retry"},
		"someone else answers, as on a Wi-Fi": {answer(http.StatusOK, "<html>Welcome</html>"), down, failure, "retry"},
	} {
		t.Run(name, func(t *testing.T) {
			got := open(t, page, []string{"es"}, []any{down, c.logout, c.then}, "sign-out")

			if !slices.Equal(got.visible(), []string{unavailable, c.want}) || got.Focused[1] != c.focus {
				t.Errorf("shows %q with the focus on %q, want %q, then %q and %q", got.visible(), got.Focused[1], unavailable, c.want, c.focus)
			}
			if want := []string{askedOnce, on, askedOnce}; !slices.Equal(got.Calls, want) {
				t.Errorf("it made the calls %q, want %q", got.Calls, want)
			}
		})
	}
}

// Another tab signs out, or in with another account, and this one shows what
// was.
func TestThePageAsksAgainWhenItsTabIsBack(t *testing.T) {
	const (
		signedIn  = "signed-in continue another sign-out"
		failure   = "signed-in sign-out-failed continue another sign-out"
		signedOut = "signed-out sign-in"
		on        = "POST /_edity/api/auth/logout"
	)
	lt := newLoginTest(t)
	b := lt.loggedIn()
	page, before := b.get(continuePath), b.session()
	other := answer(http.StatusOK, `{"name":"Bea","locale":"en","site":"edity-sandbox","permissions":["edit"]}`)
	none := answer(http.StatusUnauthorized, "")
	logout, refused := answer(http.StatusNoContent, ""), answer(http.StatusForbidden, "no")

	for name, c := range map[string]struct {
		answers []any
		clicks  []string
		visible []string
		called  string // Who it says is signed in at the end, or was.
		focus   string
		calls   []string
	}{
		"signed out": {[]any{before, none}, []string{"hide", "return"},
			[]string{signedIn, signedIn, signedOut}, "Ana García", "", []string{askedOnce, askedOnce}},
		"another account": {[]any{before, other}, []string{"hide", "return"},
			[]string{signedIn, signedIn, signedIn}, "Bea", "", []string{askedOnce, askedOnce}},
		"a failure that still stands": {[]any{before, refused, before, before}, []string{"sign-out", "hide&return"},
			[]string{signedIn, failure, failure}, "Ana García", "continue", []string{askedOnce, on, askedOnce, askedOnce}},
		"a failure that no longer does": {[]any{before, refused, before, none}, []string{"sign-out", "hide&return"},
			[]string{signedIn, failure, signedOut}, "Ana García", "sign-in", []string{askedOnce, on, askedOnce, askedOnce}},
		"signed out, before the first answer": {[]any{late{before}, none}, []string{"hide&return"},
			[]string{"checking", signedOut}, "", "", []string{askedOnce, askedOnce}},
		"another account, before the first answer": {[]any{late{before}, other}, []string{"hide&return"},
			[]string{"checking", signedIn}, "Bea", "", []string{askedOnce, askedOnce}},
		"while signing out, answered later": {[]any{before, late{logout}, none}, []string{"sign-out&hide&return", "hide"},
			[]string{signedIn, "checking", signedOut}, "Ana García", "sign-in", []string{askedOnce, on, askedOnce}},
		"while signing out": {[]any{before, logout, none}, []string{"sign-out&hide&return"},
			[]string{signedIn, signedOut}, "Ana García", "sign-in", []string{askedOnce, on, askedOnce}},
		"and then signing out, answered first": {[]any{before, late{other}, logout, none}, []string{"hide&return&sign-out", "hide"},
			[]string{signedIn, signedOut, signedOut}, "Ana García", "sign-in", []string{askedOnce, askedOnce, on, askedOnce}},
		"and then signing out, answered later": {[]any{before, other, late{logout}, none}, []string{"hide&return&sign-out", "hide"},
			[]string{signedIn, "checking", signedOut}, "Ana García", "sign-in", []string{askedOnce, askedOnce, on, askedOnce}},
	} {
		t.Run(name, func(t *testing.T) {
			got := open(t, page, []string{"es"}, c.answers, c.clicks...)

			if !slices.Equal(got.visible(), c.visible) {
				t.Errorf("shows %q, want %q", got.visible(), c.visible)
			}
			last := len(got.Steps) - 1
			if got.Steps[last].Name != c.called || got.Focused[last] != c.focus {
				t.Errorf("names %q with the focus on %q, want %q and %q", got.Steps[last].Name, got.Focused[last], c.called, c.focus)
			}
			if !slices.Equal(got.Calls, c.calls) {
				t.Errorf("it made the calls %q, want %q", got.Calls, c.calls)
			}
		})
	}
}

// Going Back to a login that is over, and finishing it again, is what brings
// most people here.
func TestALoginFinishedAgainLeadsToTheSessionItGave(t *testing.T) {
	lt := newLoginTest(t)
	b := lt.browser("sandbox.example.com")
	callback := lt.zitadel.LogIn(t, b.started(), ana)
	wantAnswer(t, "the login", b.get(callback), "303")

	again := b.get(callback)

	wantPage(t, again, http.StatusBadRequest, "/")
	if got := open(t, again, []string{"es"}, []any{b.session()}).Steps[0]; got.Visible != "problem signed-in continue another sign-out" {
		t.Errorf("shows %+v, want the session and what went wrong", got)
	}
}

func TestALoginThatFailsLeadsBackToWhereItStarted(t *testing.T) {
	const start = "/_edity/login?return=/precios%3Fplan%3D2"
	for name, c := range map[string]struct {
		finish func(lt *loginTest, b *browser, authorize string) string
		status int
		back   string
	}{
		"cancelled": {func(lt *loginTest, _ *browser, authorize string) string {
			return lt.zitadel.Cancel(t, authorize)
		}, http.StatusBadRequest, "/precios?plan=2"},
		"no access": {func(lt *loginTest, _ *browser, authorize string) string {
			return lt.zitadel.LogIn(t, authorize, luis)
		}, http.StatusForbidden, "/precios?plan=2"},
		"no name": {func(lt *loginTest, _ *browser, authorize string) string {
			nameless := ana
			nameless.Name = ""
			return lt.zitadel.LogIn(t, authorize, nameless)
		}, http.StatusForbidden, "/precios?plan=2"},
		"Zitadel down": {func(lt *loginTest, _ *browser, authorize string) string {
			defer lt.zitadel.Stop()
			return lt.zitadel.LogIn(t, authorize, ana)
		}, http.StatusServiceUnavailable, "/precios?plan=2"},
		// The browser no longer has the login's cookie, or it is another's.
		"expired": {func(lt *loginTest, _ *browser, authorize string) string {
			lt.now = lt.now.Add(10 * time.Minute)
			return lt.zitadel.LogIn(t, authorize, ana)
		}, http.StatusBadRequest, "/"},
		"of another tab": {func(lt *loginTest, b *browser, authorize string) string {
			b.started()
			return lt.zitadel.LogIn(t, authorize, ana)
		}, http.StatusBadRequest, "/"},
	} {
		t.Run(name, func(t *testing.T) {
			lt := newLoginTest(t)
			b := lt.browser("sandbox.example.com")
			authorize := b.get(start).Header().Get("Location")

			rec := b.get(c.finish(lt, b, authorize))

			wantPage(t, rec, c.status, c.back)
			noSession(t, rec)
			if !strings.Contains(rec.Body.String(), `<p id="problem"><span lang="es">`) {
				t.Errorf("the page doesn't say what went wrong: %s", rec.Body)
			}
		})
	}

	t.Run("not started", func(t *testing.T) {
		lt := newLoginTest(t)
		lt.zitadel.Stop()
		wantPage(t, lt.browser("sandbox.example.com").get(start), http.StatusServiceUnavailable, "/precios?plan=2")
	})
}
