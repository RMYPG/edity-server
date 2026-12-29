package server_test

import (
	"encoding/base64"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/RMYPG/edity-server/internal/access"
	"github.com/RMYPG/edity-server/internal/apitest"
	"github.com/RMYPG/edity-server/internal/database"
	"github.com/RMYPG/edity-server/internal/login"
	"github.com/RMYPG/edity-server/internal/oidctest"
	"github.com/RMYPG/edity-server/internal/postgrestest"
	"github.com/RMYPG/edity-server/internal/progress"
	"github.com/RMYPG/edity-server/internal/publish"
	"github.com/RMYPG/edity-server/internal/release"
	"github.com/RMYPG/edity-server/internal/server"
	"github.com/RMYPG/edity-server/internal/site"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

const clientID = "337@edity"

var sessionKey = []byte("0123456789abcdef0123456789abcdef")

// The Zitadel organization of Edity's people, and another.
const (
	peopleOrg = "410000000000000001"
	otherOrg  = "410000000000000002"
)

// ana may do everything on edity-sandbox.
var ana = oidctest.Person{
	Subject: "2200", Name: "Ana García", Locale: "es", Email: "ana@example.com", OrganizationID: peopleOrg,
}

// luis has an account like ana's, and no access to anything.
var luis = oidctest.Person{
	Subject: "3300", Name: "Luis Pérez", Locale: "es", Email: "luis@example.com", OrganizationID: peopleOrg,
}

// outsider is of another organization.
var outsider = oidctest.Person{
	Subject: "4400", Name: "Eva Ruiz", Locale: "es", Email: "eva@example.com", OrganizationID: otherOrg,
}

// loginTest is a server of the two Sites, whose Clients log in at a fake
// Zitadel and whose access is in a real database.
type loginTest struct {
	t         *testing.T
	zitadel   *oidctest.Provider
	publisher server.Publisher
	// published is the publisher, until a test sets another.
	published *fakePublisher
	limit     server.RateLimit
	now       time.Time
	key       []byte
	logs      *syncBuffer
	// handler is the server, held to the OpenAPI file.
	server, handler http.Handler

	// deciding is what the server asks at each request, until a test sets
	// another: people, which also signs them in. sql is a connection that
	// stays when nothing else can connect.
	deciding server.Access
	people   *access.Access
	sql      *pgx.Conn
	// sandbox is what edity-sandbox was set up with, with ana as its
	// Administrator, and fisioindoor what the other Site was, with someone else.
	sandbox, fisioindoor access.SetupResult
}

func newLoginTest(t *testing.T) *loginTest {
	t.Helper()
	db := postgrestest.Migrated(t)
	pool, err := pgxpool.New(t.Context(), db.URL(database.Runtime))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	lt := &loginTest{
		t: t, zitadel: oidctest.New(t, clientID), now: time.Now(), key: sessionKey, logs: &syncBuffer{},
		published: &fakePublisher{published: publish.Published{SHA: "4f9d2c1a7b3e8f60d5a9c2b1e7f40386a5d1c9e2", Version: release.Version{1, 4, 3}}},
		people:    access.New(pool), sql: db.Connect(t, postgrestest.Superuser),
	}
	lt.publisher, lt.deciding = lt.published, lt.people
	lt.sandbox = lt.setUp("edity-sandbox", ana, access.View, access.Edit, access.Publish)
	lt.fisioindoor = lt.setUp("fisioindoor", oidctest.Person{Subject: "1000", Name: "The Developer"})
	lt.start()
	return lt
}

// setUp creates a Site and its Organization, whose Administrator is person.
func (lt *loginTest) setUp(slug string, person oidctest.Person, permissions ...access.Action) access.SetupResult {
	lt.t.Helper()
	made, err := lt.people.SetUp(lt.t.Context(), access.Setup{
		Developer:     access.Account{Issuer: lt.zitadel.Issuer(), Subject: "1000", Name: "The Developer"},
		Administrator: access.Account{Issuer: lt.zitadel.Issuer(), Subject: person.Subject, Name: "Called otherwise before"},
		Organization:  "The business of " + slug, Site: slug, Permissions: permissions, Reason: "a test",
	})
	if err != nil {
		lt.t.Fatal(err)
	}
	return made
}

func (lt *loginTest) exec(sql string, args ...any) {
	lt.t.Helper()
	if _, err := lt.sql.Exec(lt.t.Context(), sql, args...); err != nil {
		lt.t.Fatalf("%s: %v", sql, err)
	}
}

// count is the one number that sql selects.
func (lt *loginTest) count(sql string, args ...any) (n int) {
	lt.t.Helper()
	if err := lt.sql.QueryRow(lt.t.Context(), sql, args...).Scan(&n); err != nil {
		lt.t.Fatalf("%s: %v", sql, err)
	}
	return n
}

// permit changes what ana may do on edity-sandbox.
func (lt *loginTest) permit(permissions ...access.Action) {
	lt.t.Helper()
	lt.exec("DELETE FROM grant_permission WHERE grant_id = $1", *lt.sandbox.GrantID)
	lt.exec("INSERT INTO grant_permission(grant_id, permission) SELECT $1, unnest($2::text[])", *lt.sandbox.GrantID, permissions)
}

// join makes ana a Member of fisioindoor's Organization too, who has permissions
// on all its Sites.
func (lt *loginTest) join(permissions ...access.Action) {
	lt.t.Helper()
	ana, org := lt.sandbox.AdministratorID, lt.fisioindoor.OrganizationID
	lt.exec("INSERT INTO member(organization_id, id, actor_id) VALUES ($1, $2, $2)", org, ana)
	lt.exec("INSERT INTO organization_access(id, organization_id, member_id, given_by) VALUES ($1, $2, $1, $1)", ana, org)
	lt.exec("INSERT INTO organization_grant_permission(grant_id, permission) SELECT $1, unnest($2::text[])", ana, permissions)
}

// collaborate is join, once fisioindoor's Organization collaborates on
// edity-sandbox, where its people may do everything.
func (lt *loginTest) collaborate(permissions ...access.Action) {
	lt.t.Helper()
	org, on := lt.fisioindoor.OrganizationID, lt.sandbox.SiteID
	lt.exec("INSERT INTO site_organization(organization_id, site_id, role) VALUES ($1, $2, 'collaborator')", org, on)
	lt.exec("INSERT INTO permission_cap(organization_id, site_id, permission) SELECT $1, $2, name FROM permission", org, on)
	lt.join(permissions...)
}

// database lets the server reach its database, or cuts it off.
func (lt *loginTest) database(up bool) {
	lt.t.Helper()
	var name string
	if err := lt.sql.QueryRow(lt.t.Context(), "SELECT current_database()").Scan(&name); err != nil {
		lt.t.Fatal(err)
	}
	limit := -1
	if !up {
		limit = 0
	}
	// It binds everyone but the superuser of lt.sql.
	lt.exec(fmt.Sprintf("ALTER DATABASE %s CONNECTION LIMIT %d", pgx.Identifier{name}.Sanitize(), limit))
	if !up {
		lt.exec("SELECT pg_terminate_backend(pid, 5000) FROM pg_stat_activity WHERE datname = current_database() AND pid <> pg_backend_pid()")
	}
}

// start builds the server from nothing but its configuration, as a new
// process does.
func (lt *loginTest) start() {
	lt.t.Helper()
	sites, err := site.Parse(strings.NewReader(twoSites))
	if err != nil {
		lt.t.Fatal(err)
	}
	zitadel, err := login.New(login.Options{
		Issuer: lt.zitadel.Issuer(), ClientID: clientID, Key: lt.key, OrganizationID: peopleOrg, Access: lt.people,
		Now: func() time.Time { return lt.now },
	})
	if err != nil {
		lt.t.Fatal(err)
	}
	lt.server = server.New(sites, slog.New(slog.NewJSONHandler(lt.logs, nil)), server.Services{
		Sessions: zitadel, Access: lt.deciding, Login: zitadel, Publisher: lt.publisher, RateLimit: lt.limit,
		Tracker: &fakeTracker{progress: progress.Progress{Stage: progress.Validating, Version: release.Version{1, 4, 3}}},
	})
	lt.handler = apitest.Handler(lt.t, lt.server)
}

// loggedIn is a browser where ana logged in.
func (lt *loginTest) loggedIn() *browser {
	lt.t.Helper()
	b := lt.browser("sandbox.example.com")
	if rec := b.logIn(ana, "/_edity/login"); rec.Code != http.StatusSeeOther {
		lt.t.Fatalf("logging in: status = %d, want %d: %s", rec.Code, http.StatusSeeOther, rec.Body)
	}
	return b
}

// A browser keeps cookies as a real one does, by host, path and expiry.
type browser struct {
	lt   *loginTest
	host string
	jar  *cookiejar.Jar
}

func (lt *loginTest) browser(host string) *browser {
	lt.t.Helper()
	jar, err := cookiejar.New(nil)
	if err != nil {
		lt.t.Fatal(err)
	}
	return &browser{lt: lt, host: host, jar: jar}
}

// send makes a request to the Site, with the browser's cookies for it.
func (b *browser) send(method, target string, edit func(*http.Request)) *httptest.ResponseRecorder {
	b.lt.t.Helper()
	u, err := url.Parse(target)
	if err != nil {
		b.lt.t.Fatal(err)
	}
	u.Scheme, u.Host = "https", b.host
	req := httptest.NewRequestWithContext(b.lt.t.Context(), method, u.RequestURI(), nil)
	req.Host = b.host
	for _, c := range b.jar.Cookies(u) {
		req.AddCookie(c)
	}
	if edit != nil {
		edit(req)
	}
	rec := httptest.NewRecorder()
	b.lt.handler.ServeHTTP(rec, req)
	res := rec.Result()
	defer func() { _ = res.Body.Close() }()
	b.jar.SetCookies(u, res.Cookies())
	return rec
}

func (b *browser) get(target string) *httptest.ResponseRecorder {
	b.lt.t.Helper()
	return b.send(http.MethodGet, target, nil)
}

func TestLoginRedirectsToZitadelAndBackToTheSite(t *testing.T) {
	lt := newLoginTest(t)

	rec := lt.browser("sandbox.example.com").get("/_edity/login")

	if rec.Code != http.StatusFound {
		t.Fatalf("status = %d, want %d: %s", rec.Code, http.StatusFound, rec.Body)
	}
	callback := lt.zitadel.LogIn(t, rec.Header().Get("Location"), ana)
	if want := "https://sandbox.example.com/_edity/api/auth/callback?"; !strings.HasPrefix(callback, want) {
		t.Errorf("Zitadel sends the browser back to %s, want %s…", callback, want)
	}
}

// logIn goes through a whole login, and returns the callback's answer.
func (b *browser) logIn(person oidctest.Person, target string) *httptest.ResponseRecorder {
	b.lt.t.Helper()
	rec := b.get(target)
	if rec.Code != http.StatusFound {
		b.lt.t.Fatalf("GET %s: status = %d, want %d: %s", target, rec.Code, http.StatusFound, rec.Body)
	}
	return b.get(b.lt.zitadel.LogIn(b.lt.t, rec.Header().Get("Location"), person))
}

// session asks who is logged in, as the Editor does from the page.
func (b *browser) session() *httptest.ResponseRecorder {
	b.lt.t.Helper()
	return b.get("/_edity/api/session")
}

// publish sends a Publish from the Site's own page, as the Editor does.
func (b *browser) publish() *httptest.ResponseRecorder {
	b.lt.t.Helper()
	return b.send(http.MethodPost, "/_edity/api/publish", publishing(draft))
}

// publishing makes a request the Editor's Publish of body.
func publishing(body string) func(*http.Request) {
	return func(r *http.Request) {
		fromTheSite(r)
		r.Header.Set("Content-Type", "application/json")
		r.Body = io.NopCloser(strings.NewReader(body))
		r.ContentLength = int64(len(body))
	}
}

func mustURL(t *testing.T, text string) *url.URL {
	t.Helper()
	u, err := url.Parse(text)
	if err != nil {
		t.Fatal(err)
	}
	return u
}

// progress asks how far a Publish has got.
func (b *browser) progress() *httptest.ResponseRecorder {
	b.lt.t.Helper()
	return b.get("/_edity/api/publish/" + commit)
}

func responseCookie(t *testing.T, rec *httptest.ResponseRecorder, name string) *http.Cookie {
	t.Helper()
	res := rec.Result()
	defer func() { _ = res.Body.Close() }()
	for _, c := range res.Cookies() {
		if c.Name == name {
			return c
		}
	}
	return nil
}

func TestALoginWithAccessSetsTheSessionAndTheMarker(t *testing.T) {
	lt := newLoginTest(t)
	b := lt.browser("sandbox.example.com")

	rec := b.logIn(ana, "/_edity/login?return=/precios")

	if rec.Code != http.StatusSeeOther {
		t.Fatalf("status = %d, want %d: %s", rec.Code, http.StatusSeeOther, rec.Body)
	}
	if got := rec.Header().Get("Location"); got != "/precios" {
		t.Errorf("Location = %q, want /precios", got)
	}
	const thirtyDays = 30 * 24 * 60 * 60
	session := responseCookie(t, rec, "edity_session")
	if session == nil {
		t.Fatal("no session cookie")
	}
	if session.Path != "/_edity/api" || !session.HttpOnly || !session.Secure || session.MaxAge != thirtyDays || session.SameSite != http.SameSiteStrictMode {
		t.Errorf("session cookie = %+v, want HttpOnly, Secure and SameSite=Strict on /_edity/api for 30 days", session)
	}
	marker := responseCookie(t, rec, "edity")
	if marker == nil {
		t.Fatal("no marker cookie")
	}
	if marker.Value != "1" || marker.Path != "/" || marker.HttpOnly || !marker.Secure || marker.MaxAge != thirtyDays {
		t.Errorf("marker cookie = %+v, want edity=1 on /, readable by the page, for 30 days", marker)
	}

	rec = b.session()
	if rec.Code != http.StatusOK {
		t.Fatalf("GET session: status = %d, want 200: %s", rec.Code, rec.Body)
	}
	if want := `{"name":"Ana García","locale":"es","site":"edity-sandbox","permissions":["view","edit","publish"]}` + "\n"; rec.Body.String() != want {
		t.Errorf("session = %s, want %s", rec.Body, want)
	}
	if got := rec.Header().Get("Cache-Control"); got != "no-store" {
		t.Errorf("Cache-Control = %q, want no-store", got)
	}
}

// noSession fails t unless rec sets no session and no marker.
func noSession(t *testing.T, rec *httptest.ResponseRecorder) {
	t.Helper()
	for _, name := range []string{"edity_session", "edity"} {
		if c := responseCookie(t, rec, name); c != nil && c.MaxAge >= 0 {
			t.Errorf("the response sets the cookie %s", name)
		}
	}
}

// sessionEnded fails t unless rec cleared both of the session's cookies and
// the browser is logged out.
func sessionEnded(t *testing.T, b *browser, rec *httptest.ResponseRecorder) {
	t.Helper()
	for name, path := range map[string]string{"edity_session": "/_edity/api", "edity": "/"} {
		if c := responseCookie(t, rec, name); c == nil || c.MaxAge >= 0 || c.Path != path {
			t.Errorf("cookie %s = %+v, want it cleared on %s", name, c, path)
		}
	}
	if rec := b.session(); rec.Code != http.StatusUnauthorized {
		t.Errorf("GET session: status = %d, want 401: %s", rec.Code, rec.Body)
	}
}

func TestEveryLoginAsksForEditysPeopleAndTheirAddress(t *testing.T) {
	lt := newLoginTest(t)
	for _, host := range []string{"sandbox.example.com", "www.sandbox.example.com", "fisioindoor.example.com"} {
		u, err := url.Parse(lt.browser(host).started())
		if err != nil {
			t.Fatal(err)
		}
		want := []string{"openid", "profile", "email", "urn:zitadel:iam:org:id:" + peopleOrg}
		if got := strings.Fields(u.Query().Get("scope")); !slices.Equal(got, want) {
			t.Errorf("%s asks for %q, want %q", host, got, want)
		}
	}
}

// askingFor is authorize as a browser can change it: asking for the
// organization org, or for none when org is empty.
func askingFor(t *testing.T, authorize, org string) string {
	t.Helper()
	u, err := url.Parse(authorize)
	if err != nil {
		t.Fatal(err)
	}
	scopes := slices.DeleteFunc(strings.Fields(u.Query().Get("scope")), func(scope string) bool {
		return strings.HasPrefix(scope, "urn:zitadel:iam:org:id:")
	})
	if org != "" {
		scopes = append(scopes, "urn:zitadel:iam:org:id:"+org)
	}
	return withQuery(t, authorize, "scope", strings.Join(scopes, " "))
}

func TestAnAccountOfAnotherOrganizationIsRefused(t *testing.T) {
	for name, c := range map[string]struct {
		person oidctest.Person
		org    string
		edit   func(map[string]any)
	}{
		"asking for no organization": {person: outsider},
		"asking for their own":       {person: outsider, org: otherOrg},
		// Zitadel then leaves out the person's organization, so the server
		// can't tell whose account this is.
		"of Edity's people, asking for none": {person: ana},
		"with the right organization only as the one asked for": {person: ana, org: peopleOrg, edit: func(claims map[string]any) {
			claims["urn:zitadel:iam:user:resourceowner:id"] = otherOrg
		}},
	} {
		t.Run(name, func(t *testing.T) {
			lt := newLoginTest(t)
			b := lt.loggedIn()
			lt.zitadel.EditUserInfo = c.edit

			rec := b.get(lt.zitadel.LogIn(t, askingFor(t, b.started(), c.org), c.person))

			wantRefusal(t, rec, "wrong_account")
			noSession(t, rec)
			sessionEnded(t, b, rec)
			if got := lt.count("SELECT count(*) FROM identity_account WHERE subject = $1", outsider.Subject); got != 0 {
				t.Error("the outsider became a Person")
			}
		})
	}
}

func TestASessionKnowsWhoLoggedIn(t *testing.T) {
	lt := newLoginTest(t)
	b := lt.loggedIn()

	if rec := b.publish(); rec.Code != http.StatusAccepted {
		t.Fatalf("status = %d, want %d: %s", rec.Code, http.StatusAccepted, rec.Body)
	}

	want := publish.Author{
		Site: lt.sandbox.SiteID, Actor: access.Actor{ID: lt.sandbox.AdministratorID},
		Organization: lt.sandbox.OrganizationID, Member: lt.sandbox.MemberID,
	}
	if got := lt.published.authors[0]; got != want {
		t.Errorf("published as %+v, want %+v", got, want)
	}
}

func TestASessionSurvivesARestartOfTheServer(t *testing.T) {
	lt := newLoginTest(t)
	b := lt.browser("sandbox.example.com")
	b.logIn(ana, "/_edity/login")

	// The new server shares nothing with the old but its key, and has no
	// need of Zitadel to know the session.
	lt.zitadel.Stop()
	lt.start()

	rec := b.session()
	if rec.Code != http.StatusOK {
		t.Fatalf("GET session after a restart: status = %d, want 200: %s", rec.Code, rec.Body)
	}
	if !strings.Contains(rec.Body.String(), "Ana García") {
		t.Errorf("session = %s, want Ana's", rec.Body)
	}
}

func TestASessionIsGoneIfTheKeyChanges(t *testing.T) {
	lt := newLoginTest(t)
	b := lt.browser("sandbox.example.com")
	b.logIn(ana, "/_edity/login")

	lt.key = []byte("fedcba9876543210fedcba9876543210")
	lt.start()

	if rec := b.session(); rec.Code != http.StatusUnauthorized {
		t.Errorf("GET session: status = %d, want 401: %s", rec.Code, rec.Body)
	}
}

func TestASessionLastsThirtyDays(t *testing.T) {
	lt := newLoginTest(t)
	b := lt.browser("sandbox.example.com")
	b.logIn(ana, "/_edity/login")

	lt.now = lt.now.Add(30*24*time.Hour - time.Minute)
	if rec := b.session(); rec.Code != http.StatusOK {
		t.Errorf("GET session a minute before it expires: status = %d, want 200", rec.Code)
	}

	lt.now = lt.now.Add(time.Minute)
	if rec := b.session(); rec.Code != http.StatusUnauthorized {
		t.Errorf("GET session once it expired: status = %d, want 401", rec.Code)
	}
}

func TestASessionIsOnlyForItsOwnSite(t *testing.T) {
	lt := newLoginTest(t)
	sealed := responseCookie(t, lt.browser("sandbox.example.com").logIn(ana, "/_edity/login"), "edity_session").Value
	// Ana may do the same on the other Site, once she logs in there.
	lt.join(access.View, access.Edit, access.Publish)
	if rec := lt.browser("fisioindoor.example.com").logIn(ana, "/_edity/login"); rec.Code != http.StatusSeeOther {
		t.Fatalf("logging in on the other Site: status = %d: %s", rec.Code, rec.Body)
	}

	rec := lt.browser("fisioindoor.example.com").send(http.MethodGet, "/_edity/api/session", func(r *http.Request) {
		r.AddCookie(&http.Cookie{Name: "edity_session", Value: sealed})
	})

	if rec.Code != http.StatusUnauthorized {
		t.Errorf("GET session on another Site: status = %d, want 401: %s", rec.Code, rec.Body)
	}
}

func TestWhatIsNotASessionGets401(t *testing.T) {
	lt := newLoginTest(t)
	b := lt.browser("sandbox.example.com")
	started := b.get("/_edity/login")
	attempt := responseCookie(t, started, "edity_login").Value
	sealed := responseCookie(t, b.logIn(ana, "/_edity/login"), "edity_session").Value

	for name, value := range map[string]string{
		"garbage":     "not-a-session",
		"empty":       "",
		"tampered":    sealed[:len(sealed)-2] + "AA",
		"a login's":   attempt,
		"unencrypted": base64.RawURLEncoding.EncodeToString([]byte(`{"site":"edity-sandbox","name":"Eve","locale":"es","expires":"2999-01-01T00:00:00Z"}`)),
	} {
		rec := lt.browser("sandbox.example.com").send(http.MethodGet, "/_edity/api/session", func(r *http.Request) {
			r.AddCookie(&http.Cookie{Name: "edity_session", Value: value})
		})
		if rec.Code != http.StatusUnauthorized {
			t.Errorf("%s: status = %d, want 401: %s", name, rec.Code, rec.Body)
		}
	}
}

// started begins a login, and returns the URL of Zitadel's login.
func (b *browser) started() string {
	b.lt.t.Helper()
	rec := b.get("/_edity/login")
	if rec.Code != http.StatusFound {
		b.lt.t.Fatalf("GET login: status = %d, want %d: %s", rec.Code, http.StatusFound, rec.Body)
	}
	return rec.Header().Get("Location")
}

// withQuery is target with its query's name set to value, or removed when
// value is empty.
func withQuery(t *testing.T, target, name, value string) string {
	t.Helper()
	u, err := url.Parse(target)
	if err != nil {
		t.Fatal(err)
	}
	q := u.Query()
	q.Del(name)
	if value != "" {
		q.Set(name, value)
	}
	u.RawQuery = q.Encode()
	return u.String()
}

func TestWhatIsNotTheEndOfThisBrowsersLoginGetsNoSession(t *testing.T) {
	const callback = "/_edity/api/auth/callback"
	forged := func(lt *loginTest, b *browser) *httptest.ResponseRecorder {
		return b.get(lt.zitadel.LogIn(t, b.started(), ana))
	}
	for name, finish := range map[string]func(lt *loginTest, b *browser) *httptest.ResponseRecorder{
		"no login started": func(_ *loginTest, b *browser) *httptest.ResponseRecorder {
			return b.get(callback + "?code=a-code&state=a-state")
		},
		"another state": func(lt *loginTest, b *browser) *httptest.ResponseRecorder {
			return b.get(withQuery(t, lt.zitadel.LogIn(t, b.started(), ana), "state", "another"))
		},
		"no state": func(lt *loginTest, b *browser) *httptest.ResponseRecorder {
			return b.get(withQuery(t, lt.zitadel.LogIn(t, b.started(), ana), "state", ""))
		},
		"no code": func(lt *loginTest, b *browser) *httptest.ResponseRecorder {
			return b.get(withQuery(t, lt.zitadel.LogIn(t, b.started(), ana), "code", ""))
		},
		"cancelled at Zitadel": func(lt *loginTest, b *browser) *httptest.ResponseRecorder {
			return b.get(lt.zitadel.Cancel(t, b.started()))
		},
		"a code Zitadel refuses": func(lt *loginTest, b *browser) *httptest.ResponseRecorder {
			return b.get(withQuery(t, lt.zitadel.LogIn(t, b.started(), ana), "code", "not-the-code"))
		},
		"another browser's callback": func(lt *loginTest, b *browser) *httptest.ResponseRecorder {
			b.started()
			return b.get(lt.zitadel.LogIn(t, lt.browser("sandbox.example.com").started(), ana))
		},
		"started too long ago": func(lt *loginTest, b *browser) *httptest.ResponseRecorder {
			authorize := b.started()
			lt.now = lt.now.Add(10 * time.Minute)
			return b.get(lt.zitadel.LogIn(t, authorize, ana))
		},
		"started on another Site": func(lt *loginTest, _ *browser) *httptest.ResponseRecorder {
			sandbox := lt.browser("sandbox.example.com")
			authorize := sandbox.started()
			attempt := jarCookie(t, sandbox, callback, "edity_login")
			return lt.browser("fisioindoor.example.com").send(http.MethodGet, lt.zitadel.LogIn(t, authorize, ana), func(r *http.Request) {
				r.AddCookie(&http.Cookie{Name: "edity_login", Value: attempt})
			})
		},
		"an ID token signed with another key": func(lt *loginTest, b *browser) *httptest.ResponseRecorder {
			lt.zitadel.Forge = true
			return forged(lt, b)
		},
		"another login's nonce": func(lt *loginTest, b *browser) *httptest.ResponseRecorder {
			lt.zitadel.EditIDToken = func(c map[string]any) { c["nonce"] = "another" }
			return forged(lt, b)
		},
		"an ID token for another client": func(lt *loginTest, b *browser) *httptest.ResponseRecorder {
			lt.zitadel.EditIDToken = func(c map[string]any) { c["aud"] = []string{"another@edity"} }
			return forged(lt, b)
		},
		"an ID token from another issuer": func(lt *loginTest, b *browser) *httptest.ResponseRecorder {
			lt.zitadel.EditIDToken = func(c map[string]any) { c["iss"] = "https://evil.example.com" }
			return forged(lt, b)
		},
		"an expired ID token": func(lt *loginTest, b *browser) *httptest.ResponseRecorder {
			lt.zitadel.EditIDToken = func(c map[string]any) { c["exp"] = time.Now().Add(-time.Hour).Unix() }
			return forged(lt, b)
		},
		"userinfo about someone else": func(lt *loginTest, b *browser) *httptest.ResponseRecorder {
			lt.zitadel.EditUserInfo = func(c map[string]any) { c["sub"] = "9999" }
			return forged(lt, b)
		},
		"no one's ID token and userinfo": func(lt *loginTest, b *browser) *httptest.ResponseRecorder {
			lt.zitadel.EditIDToken = func(c map[string]any) { delete(c, "sub") }
			lt.zitadel.EditUserInfo = func(c map[string]any) { delete(c, "sub") }
			return forged(lt, b)
		},
	} {
		t.Run(name, func(t *testing.T) {
			lt := newLoginTest(t)
			b := lt.browser("sandbox.example.com")

			rec := finish(lt, b)

			if rec.Code != http.StatusBadRequest {
				t.Errorf("status = %d, want %d: %s", rec.Code, http.StatusBadRequest, rec.Body)
			}
			noSession(t, rec)
			if rec := b.session(); rec.Code != http.StatusUnauthorized {
				t.Errorf("GET session: status = %d, want 401: %s", rec.Code, rec.Body)
			}
		})
	}
}

// jarCookie is the value of the browser's cookie name at path.
func jarCookie(t *testing.T, b *browser, path, name string) string {
	t.Helper()
	for _, c := range b.jar.Cookies(&url.URL{Scheme: "https", Host: b.host, Path: path}) {
		if c.Name == name {
			return c.Value
		}
	}
	t.Fatalf("the browser has no cookie %s at %s", name, path)
	return ""
}

func TestEveryLoginAsksThePersonToAuthenticateAtZitadel(t *testing.T) {
	lt := newLoginTest(t)

	authorize, err := url.Parse(lt.browser("sandbox.example.com").started())
	if err != nil {
		t.Fatal(err)
	}

	// Without it Zitadel's own session, which a logout here leaves alone, logs
	// the browser back in with no credentials.
	if got := authorize.Query().Get("prompt"); got != "login" {
		t.Errorf("prompt = %q, want login", got)
	}
}

func TestOfTwoOverlappingLoginsTheNewestFinishes(t *testing.T) {
	lt := newLoginTest(t)
	b := lt.browser("sandbox.example.com")
	older := lt.zitadel.LogIn(t, b.started(), ana)
	newer := lt.zitadel.LogIn(t, b.started(), ana)

	if rec := b.get(older); rec.Code != http.StatusBadRequest {
		t.Fatalf("the older login's callback: status = %d, want %d: %s", rec.Code, http.StatusBadRequest, rec.Body)
	}
	if rec := b.get(newer); rec.Code != http.StatusSeeOther {
		t.Fatalf("the newer login's callback: status = %d, want %d: %s", rec.Code, http.StatusSeeOther, rec.Body)
	}

	if rec := b.session(); rec.Code != http.StatusOK {
		t.Errorf("GET session: status = %d, want 200: %s", rec.Code, rec.Body)
	}
}

func TestALoginWithoutAFitNameGetsNoSession(t *testing.T) {
	for name, edit := range map[string]func(map[string]any){
		"empty":       func(c map[string]any) { c["name"] = "" },
		"only spaces": func(c map[string]any) { c["name"] = "  \t " },
		"left out":    func(c map[string]any) { delete(c, "name") },
		"an address":  func(c map[string]any) { c["name"] = "ana@example.com" },
	} {
		t.Run(name, func(t *testing.T) {
			lt := newLoginTest(t)
			b := lt.loggedIn()
			lt.zitadel.EditUserInfo = edit

			rec := b.logIn(ana, "/_edity/login")

			if rec.Code != http.StatusForbidden || !regexp.MustCompile("name .* Developer").MatchString(rec.Body.String()) {
				t.Errorf("status = %d, want %d, and that the Developer has to fix the name: %s", rec.Code, http.StatusForbidden, rec.Body)
			}
			noSession(t, rec)
			sessionEnded(t, b, rec)
		})
	}
}

func TestALoginCanBeFinishedOnlyOnce(t *testing.T) {
	lt := newLoginTest(t)
	b := lt.browser("sandbox.example.com")
	callback := lt.zitadel.LogIn(t, b.started(), ana)

	rec := b.get(callback)

	if rec.Code != http.StatusSeeOther {
		t.Fatalf("status = %d, want %d: %s", rec.Code, http.StatusSeeOther, rec.Body)
	}
	if c := responseCookie(t, rec, "edity_login"); c == nil || c.MaxAge >= 0 {
		t.Errorf("the login's cookie is not cleared: %+v", c)
	}
	if rec := b.get(callback); rec.Code != http.StatusBadRequest {
		t.Errorf("the same callback again: status = %d, want %d", rec.Code, http.StatusBadRequest)
	}
}

func TestALoginGets503WhenZitadelCanNotBeReached(t *testing.T) {
	t.Run("starting", func(t *testing.T) {
		lt := newLoginTest(t)
		lt.zitadel.Stop()

		if rec := lt.browser("sandbox.example.com").get("/_edity/login"); rec.Code != http.StatusServiceUnavailable {
			t.Errorf("status = %d, want %d: %s", rec.Code, http.StatusServiceUnavailable, rec.Body)
		}
	})
	t.Run("finishing", func(t *testing.T) {
		lt := newLoginTest(t)
		b := lt.browser("sandbox.example.com")
		callback := lt.zitadel.LogIn(t, b.started(), ana)
		lt.zitadel.Stop()

		rec := b.get(callback)

		if rec.Code != http.StatusServiceUnavailable {
			t.Errorf("status = %d, want %d: %s", rec.Code, http.StatusServiceUnavailable, rec.Body)
		}
		noSession(t, rec)
	})
	t.Run("failing to exchange the code", func(t *testing.T) {
		lt := newLoginTest(t)
		b := lt.browser("sandbox.example.com")
		lt.zitadel.TokenStatus = http.StatusInternalServerError

		rec := b.get(lt.zitadel.LogIn(t, b.started(), ana))

		if rec.Code != http.StatusServiceUnavailable {
			t.Errorf("status = %d, want %d: %s", rec.Code, http.StatusServiceUnavailable, rec.Body)
		}
		noSession(t, rec)
	})
}

// fromTheSite makes a request come from one of the Site's own pages.
func fromTheSite(r *http.Request) {
	r.Header.Set("Origin", "https://sandbox.example.com")
}

func TestLogoutEndsTheSessionAndClearsBothCookies(t *testing.T) {
	lt := newLoginTest(t)
	b := lt.browser("sandbox.example.com")
	b.logIn(ana, "/_edity/login")

	rec := b.send(http.MethodPost, "/_edity/api/auth/logout", fromTheSite)

	if rec.Code != http.StatusNoContent {
		t.Fatalf("status = %d, want %d: %s", rec.Code, http.StatusNoContent, rec.Body)
	}
	if c := responseCookie(t, rec, "edity_session"); c == nil || c.MaxAge >= 0 || c.Path != "/_edity/api" {
		t.Errorf("session cookie = %+v, want it cleared on /_edity/api", c)
	}
	if c := responseCookie(t, rec, "edity"); c == nil || c.MaxAge >= 0 || c.Path != "/" {
		t.Errorf("marker cookie = %+v, want it cleared on /", c)
	}
	if rec := b.session(); rec.Code != http.StatusUnauthorized {
		t.Errorf("GET session: status = %d, want 401: %s", rec.Code, rec.Body)
	}
}

func TestLogoutClearsTheCookiesWithoutASessionToo(t *testing.T) {
	lt := newLoginTest(t)

	rec := lt.browser("sandbox.example.com").send(http.MethodPost, "/_edity/api/auth/logout", fromTheSite)

	if rec.Code != http.StatusNoContent {
		t.Fatalf("status = %d, want %d: %s", rec.Code, http.StatusNoContent, rec.Body)
	}
	for _, name := range []string{"edity_session", "edity"} {
		if c := responseCookie(t, rec, name); c == nil || c.MaxAge >= 0 {
			t.Errorf("cookie %s = %+v, want it cleared", name, c)
		}
	}
}

// navigatedTo tells whether the browser arrives at op, perhaps from Zitadel,
// rather than a page of the Site calling it.
func navigatedTo(op apitest.Operation) bool {
	return op.ID == "finishLogin" || op.ID == "continueFromHere"
}

func TestEveryAPICallFromAnotherOriginIsRejected(t *testing.T) {
	foreign := []string{
		"https://evil.example.com", "null", "https://fisioindoor.example.com", "http://sandbox.example.com",
		"https://sandbox.example.com:8443",
	}
	for _, op := range apitest.Operations(t) {
		if !strings.HasPrefix(op.Path, "/_edity/api/") || navigatedTo(op) {
			continue
		}
		t.Run(op.ID, func(t *testing.T) {
			lt := newLoginTest(t)
			b := lt.browser("sandbox.example.com")
			b.logIn(ana, "/_edity/login")

			for _, origin := range foreign {
				rec := b.send(op.Method, op.Example, func(r *http.Request) { r.Header.Set("Origin", origin) })
				if rec.Code != http.StatusForbidden {
					t.Errorf("Origin %s: status = %d, want %d: %s", origin, rec.Code, http.StatusForbidden, rec.Body)
				}
			}

			// Nothing happened: not even a logout.
			if rec := b.session(); rec.Code != http.StatusOK {
				t.Errorf("GET session afterwards: status = %d, want 200: %s", rec.Code, rec.Body)
			}
		})
	}
}

// A browser sends no Origin with a no-cors GET, such as an <img>'s, whatever
// page it comes from.
func TestAGetFromAnotherOriginIsRejectedEvenWithoutAnOrigin(t *testing.T) {
	for _, op := range apitest.Operations(t) {
		if op.Method != http.MethodGet || !strings.HasPrefix(op.Path, "/_edity/api/") || navigatedTo(op) {
			continue
		}
		t.Run(op.ID, func(t *testing.T) {
			lt := newLoginTest(t)
			b := lt.browser("sandbox.example.com")
			b.logIn(ana, "/_edity/login")

			for _, where := range []string{"same-site", "cross-site"} {
				rec := b.send(op.Method, op.Example, func(r *http.Request) { r.Header.Set("Sec-Fetch-Site", where) })
				if rec.Code != http.StatusForbidden {
					t.Errorf("Sec-Fetch-Site %s: status = %d, want %d: %s", where, rec.Code, http.StatusForbidden, rec.Body)
				}
			}
		})
	}
}

func TestAGetWithoutAnOriginIsAnsweredUnlessItComesFromElsewhere(t *testing.T) {
	lt := newLoginTest(t)
	b := lt.browser("sandbox.example.com")
	b.logIn(ana, "/_edity/login")

	// The page's own fetch, someone opening the URL, and what is no browser.
	for _, where := range []string{"same-origin", "none", ""} {
		rec := b.send(http.MethodGet, "/_edity/api/session", func(r *http.Request) {
			if where != "" {
				r.Header.Set("Sec-Fetch-Site", where)
			}
		})
		if rec.Code != http.StatusOK {
			t.Errorf("Sec-Fetch-Site %q: status = %d, want 200: %s", where, rec.Code, rec.Body)
		}
	}
}

func TestAPostWithoutAnOriginIsRejected(t *testing.T) {
	for _, op := range apitest.Operations(t) {
		if op.Method != http.MethodPost {
			continue
		}
		t.Run(op.ID, func(t *testing.T) {
			lt := newLoginTest(t)
			b := lt.browser("sandbox.example.com")
			b.logIn(ana, "/_edity/login")

			if rec := b.send(op.Method, op.Example, nil); rec.Code != http.StatusForbidden {
				t.Errorf("status = %d, want %d: %s", rec.Code, http.StatusForbidden, rec.Body)
			}
		})
	}
}

func TestTheSessionRouteAnswersTheSitesOwnPage(t *testing.T) {
	lt := newLoginTest(t)
	b := lt.browser("sandbox.example.com")
	b.logIn(ana, "/_edity/login")

	if rec := b.send(http.MethodGet, "/_edity/api/session", fromTheSite); rec.Code != http.StatusOK {
		t.Errorf("status = %d, want 200: %s", rec.Code, rec.Body)
	}
}

// returns are what a login can be asked to return to, and where it does.
var returns = map[string]string{
	"":                       "/",
	"/":                      "/",
	"/precios":               "/precios",
	"/precios/?plan=2":       "/precios/?plan=2",
	"//other.example/":       "/",
	"///other.example/":      "/",
	"https://other.example/": "/",
	"/\\other.example":       "/",
	"\\\\other.example":      "/",
	"/\t/other.example":      "/",
	"javascript:alert(1)":    "/",
	"precios":                "/",
	// Longer than the login's cookie can carry.
	"/" + strings.Repeat("a", 4096): "/",
	// As long as it can carry, of what a JSON string makes longest.
	"/?q=" + strings.Repeat("&", 1020): "/?q=" + strings.Repeat("&", 1020),
	// None of these is a page, and some would start a login again.
	"/_edity/login":                 "/",
	"/_edity/login?return=/precios": "/",
	"/_edity/api/continue":          "/",
	"/_edity":                       "/",
	"/%5Fedity/login":               "/",
	"/precios/../_edity/login":      "/",
	"/precios/%2e%2e/_edity/login":  "/",
	// http.Redirect would go up from within the fragment, and browsers would
	// go up from the second slash.
	"/precios#/../../_edity/login": "/",
	"/_edity//../login":            "/",
	"/precios/..":                  "/",
	"/precios#plan..2":             "/precios#plan..2",
	"/_edityfoo":                   "/_edityfoo",
	"/precios?from=/_edity/login":  "/precios?from=/_edity/login",
	`/"><script>alert(1)</script>`: `/"><script>alert(1)</script>`,
}

func TestALoginReturnsOnlyToAPathOnTheSite(t *testing.T) {
	for value, want := range returns {
		lt := newLoginTest(t)
		rec := lt.browser("sandbox.example.com").logIn(ana, "/_edity/login?return="+url.QueryEscape(value))

		if got := rec.Header().Get("Location"); rec.Code != http.StatusSeeOther || got != want {
			t.Errorf("return %q: status = %d, Location = %q, want %d and %q", value, rec.Code, got, http.StatusSeeOther, want)
		}
	}
}

func TestTheLoginsCookieFitsInABrowserWhateverItReturnsTo(t *testing.T) {
	// A browser drops a cookie whose name and value are longer than this,
	// and the callback would find no login under way.
	const browserLimit = 4096
	for _, repeated := range []string{"&", "<", ">"} {
		lt := newLoginTest(t)
		value := "/?q=" + strings.Repeat(repeated, 1020)

		rec := lt.browser("sandbox.example.com").get("/_edity/login?return=" + url.QueryEscape(value))

		c := responseCookie(t, rec, "edity_login")
		if c == nil {
			t.Fatalf("return of %q: no login cookie: status = %d", repeated, rec.Code)
		}
		if size := len(c.Name) + len(c.Value); size > browserLimit {
			t.Errorf("return of %q: the cookie is %d bytes, over the browser's %d", repeated, size, browserLimit)
		}
	}
}

func TestAClientWithNoLocaleInZitadelGetsTheSites(t *testing.T) {
	lt := newLoginTest(t)
	b := lt.browser("sandbox.example.com")
	person := ana
	person.Locale = ""
	b.logIn(person, "/_edity/login")

	rec := b.session()

	if want := `{"name":"Ana García","locale":"en","site":"edity-sandbox","permissions":["view","edit","publish"]}` + "\n"; rec.Body.String() != want {
		t.Errorf("session = %s, want %s", rec.Body, want)
	}
}

func TestOnLocalhostTheLoginRunsOverHTTP(t *testing.T) {
	lt := newLoginTest(t)
	b := lt.browser("localhost:8080")

	callback := lt.zitadel.LogIn(t, b.started(), ana)

	if want := "http://localhost:8080/_edity/api/auth/callback?"; !strings.HasPrefix(callback, want) {
		t.Errorf("Zitadel sends the browser back to %s, want %s…", callback, want)
	}
	rec := b.get(callback)
	if c := responseCookie(t, rec, "edity_session"); c == nil || c.Secure {
		t.Errorf("session cookie = %+v, want it without Secure over http", c)
	}
	if c := responseCookie(t, rec, "edity"); c == nil || c.Secure {
		t.Errorf("marker cookie = %+v, want it without Secure over http", c)
	}
}
