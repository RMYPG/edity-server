// Package login logs Clients in through Zitadel, with OIDC's authorization
// code flow and PKCE (A1), and keeps their sessions (A2).
//
// Zitadel only tells who someone is. What they may do is package access's to
// say, from Edity's own database, at the login and again at each request.
//
// A login under way and a session are each a cookie sealed with the server's
// key, so a session survives a restart of the server.
package login

import (
	"cmp"
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"crypto/subtle"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"path"
	"strings"
	"time"
	"uuid"

	"github.com/coreos/go-oidc/v3/oidc"
	"golang.org/x/oauth2"

	"github.com/RMYPG/edity-server/internal/access"
	"github.com/RMYPG/edity-server/internal/publish"
	"github.com/RMYPG/edity-server/internal/site"
)

const (
	callbackPath = "/_edity/api/auth/callback"
	// attemptLifetime is how long a Client has to log in at Zitadel.
	attemptLifetime = 10 * time.Minute
	// sessionLifetime is how long a session lasts (A2).
	sessionLifetime = 30 * 24 * time.Hour
	// organizationScope, followed by an organization's ID, has Zitadel admit
	// only its people, under its own login settings. It also has userinfo name
	// the organization of whoever logged in.
	organizationScope = "urn:zitadel:iam:org:id:"
	// maxReturn bounds the path a login comes back to, which the attempt's
	// cookie carries and a browser drops over 4 kilobytes.
	maxReturn = 1024
)

// A cookie is one of the server's cookies, as every response that sets or
// clears it writes it.
type cookie struct {
	name     string
	path     string
	httpOnly bool
	sameSite http.SameSite
	lifetime time.Duration
}

var (
	// attemptCookie holds a login under way, from the redirect to Zitadel
	// until Zitadel sends the browser back: a navigation from another site,
	// so not SameSite=Strict.
	attemptCookie = cookie{"edity_login", callbackPath, true, http.SameSiteLaxMode, attemptLifetime}
	// sessionCookie is the session, HttpOnly and for the API alone (A2). Only
	// the page's own calls to the API need it.
	sessionCookie = cookie{"edity_session", "/_edity/api", true, http.SameSiteStrictMode, sessionLifetime}
	// markerCookie tells the page's inline check to load the Editor (A4), so
	// the page has to be able to read it.
	markerCookie = cookie{"edity", "/", false, http.SameSiteLaxMode, sessionLifetime}
)

// set writes the cookie to the browser, over https unless on loopback.
func (c cookie) set(w http.ResponseWriter, r *http.Request, value string) {
	http.SetCookie(w, c.with(r, value, int(c.lifetime.Seconds())))
}

// clear removes the cookie from the browser.
func (c cookie) clear(w http.ResponseWriter, r *http.Request) {
	http.SetCookie(w, c.with(r, "", -1))
}

func (c cookie) with(r *http.Request, value string, maxAge int) *http.Cookie {
	//nolint:gosec // HttpOnly and SameSite are each cookie's above, and Secure is off only on loopback.
	return &http.Cookie{
		Name: c.name, Value: value, Path: c.path, MaxAge: maxAge,
		HttpOnly: c.httpOnly, Secure: isSecure(r), SameSite: c.sameSite,
	}
}

// ErrNotALogin is a callback that is not the end of a login this browser
// started.
var ErrNotALogin = errors.New("not the end of a login this browser started")

// ErrUnfitName is a login by someone whose name in Zitadel can't be shown to
// other people, or who has none.
var ErrUnfitName = access.ErrUnfitName

// The Reasons a login is refused for before access is asked anything.
const (
	// WrongAccount is an account of another Zitadel organization than the one
	// that holds Edity's people.
	WrongAccount access.Reason = "wrong_account"
	// EmailUnverified is an account whose email address isn't confirmed.
	EmailUnverified access.Reason = "email_unverified"
)

// A RefusedError is a login by someone Zitadel knows and the Site doesn't let
// in.
type RefusedError struct {
	Reason access.Reason
	// NoSites is someone who may open no Site at all, such as everyone who logs
	// in for the first time.
	NoSites bool
}

func (e *RefusedError) Error() string { return "the login was refused: " + string(e.Reason) }

// ErrNoSession is a request with no session, or one that no longer counts.
var ErrNoSession = errors.New("no session")

// Options are what a Zitadel needs.
type Options struct {
	// Issuer is the Zitadel instance's URL.
	Issuer string
	// ClientID is the server's OIDC client: one with PKCE and no secret.
	ClientID string
	// Key seals the cookies, 32 bytes.
	Key []byte
	// OrganizationID is the Zitadel organization that holds the accounts of
	// Edity's people. Nobody of another one is let in.
	OrganizationID string
	// Access knows the People, and what each may do.
	Access *access.Access
	// HTTP is how the server calls Zitadel. A client with a 10-second
	// timeout when it is nil.
	HTTP *http.Client
	// Now is time.Now when it is nil.
	Now func() time.Time
}

// Zitadel logs Clients in through a Zitadel instance. It reads the instance's
// endpoints the first time it needs them, so the server starts, and serves
// everything else, while Zitadel can't be reached.
type Zitadel struct {
	issuer         string
	clientID       string
	organizationID string
	access         *access.Access
	sealer         sealer
	client         *http.Client
	now            func() time.Time

	providerLock lock
	provider     *oidc.Provider
}

// A lock is a mutex whose wait ends with a context. Its holders wait on
// Zitadel, for as long as their own contexts allow, and a sync.Mutex would
// keep a login queued behind them past its own deadline.
type lock chan struct{}

func newLock() lock { return make(lock, 1) }

// acquire takes the lock, or returns the context's error once it ends.
func (l lock) acquire(ctx context.Context) error {
	select {
	case l <- struct{}{}:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (l lock) release() { <-l }

// New returns a Zitadel. Its error says only that the key is wrong, or what is
// missing: no key is ever in it.
func New(o Options) (*Zitadel, error) {
	if o.OrganizationID == "" || o.Access == nil {
		return nil, errors.New("the Zitadel organization of Edity's people or the access to its database is missing")
	}
	block, err := aes.NewCipher(o.Key)
	if err != nil {
		return nil, fmt.Errorf("the session key is not an AES key: %d bytes", len(o.Key))
	}
	aead, err := cipher.NewGCMWithRandomNonce(block)
	if err != nil {
		return nil, err
	}
	z := &Zitadel{
		issuer: o.Issuer, clientID: o.ClientID, organizationID: o.OrganizationID, access: o.Access,
		sealer: sealer{aead}, client: o.HTTP, now: o.Now,
		providerLock: newLock(),
	}
	if z.client == nil {
		z.client = &http.Client{Timeout: 10 * time.Second}
	}
	if z.now == nil {
		z.now = time.Now
	}
	return z, nil
}

// discover returns the instance's endpoints, read once.
func (z *Zitadel) discover(ctx context.Context) (*oidc.Provider, error) {
	if err := z.providerLock.acquire(ctx); err != nil {
		return nil, fmt.Errorf("reading Zitadel's endpoints: %w", err)
	}
	defer z.providerLock.release()
	if z.provider != nil {
		return z.provider, nil
	}
	provider, err := oidc.NewProvider(oidc.ClientContext(ctx, z.client), z.issuer)
	if err != nil {
		return nil, fmt.Errorf("reading Zitadel's endpoints: %w", err)
	}
	z.provider = provider
	return provider, nil
}

// config is the login's OAuth 2.0 flow, for the hostname r came to.
func (z *Zitadel) config(provider *oidc.Provider, r *http.Request) *oauth2.Config {
	endpoint := provider.Endpoint()
	// The client has no secret. The default would try again another way
	// after a refusal, with a code that works only once.
	endpoint.AuthStyle = oauth2.AuthStyleInParams
	return &oauth2.Config{
		ClientID:    z.clientID,
		Endpoint:    endpoint,
		RedirectURL: callbackURL(r),
		Scopes:      []string{oidc.ScopeOpenID, oidc.ScopeProfile, oidc.ScopeEmail, organizationScope + z.organizationID},
	}
}

// An attempt is a login under way, which ties the callback to the browser
// that started it.
type attempt struct {
	Site     string `json:"site"`
	State    string `json:"state"`
	Nonce    string `json:"nonce"`
	Verifier string `json:"verifier"`
	// Return is bytes because JSON writes them in base64. Its escapes can make
	// a string six times as long, past what a browser keeps in a cookie.
	Return  []byte    `json:"return"`
	Expires time.Time `json:"expires"`
}

// Start begins a login on s. It sets the attempt's cookie and returns the URL
// of Zitadel's login to send the browser to.
func (z *Zitadel) Start(w http.ResponseWriter, r *http.Request, s site.Site) (string, error) {
	provider, err := z.discover(r.Context())
	if err != nil {
		return "", err
	}
	a := attempt{
		Site:     s.ID,
		State:    rand.Text(),
		Nonce:    rand.Text(),
		Verifier: oauth2.GenerateVerifier(),
		Return:   []byte(ReturnPath(r.URL.Query().Get("return"))),
		Expires:  z.now().Add(attemptLifetime),
	}
	sealed, err := z.sealer.seal(attemptCookie.name, a)
	if err != nil {
		return "", err
	}
	attemptCookie.set(w, r, sealed)
	return z.config(provider, r).AuthCodeURL(a.State, oidc.Nonce(a.Nonce), oauth2.S256ChallengeOption(a.Verifier),
		// Zitadel keeps its own session, which a logout here leaves alone.
		// Without this it would log the browser back in with no credentials,
		// and offer no other account to someone refused for lack of access.
		oauth2.SetAuthURLParam("prompt", "login")), nil
}

// The sessions this server writes, and the only ones it reads. Any other
// format, older or newer, is no session. So is one for another purpose, which
// a later kind of visitor would have.
const (
	sessionFormat  = 2
	purposeEditing = "editing"
)

// A session is a Person signed in on one Site, which its cookie holds. It says
// nothing about what they may do.
type session struct {
	Format  int    `json:"format"`
	Purpose string `json:"purpose"`
	// ID tells this session from the Person's others.
	ID uuid.UUID `json:"id"`
	// Site is the Site's, which outlives its address name.
	Site    uuid.UUID `json:"site"`
	Person  uuid.UUID `json:"person"`
	Account uuid.UUID `json:"account"`
	Epoch   int64     `json:"epoch"`
	Locale  string    `json:"locale"`
	// SignedIn is when they authenticated.
	SignedIn time.Time `json:"signedIn"`
	Expires  time.Time `json:"expires"`
}

// Finish ends a login on s: it sets the session's cookies, and returns the
// path to send the browser back to, also with an error once it knows that the
// login is this browser's. Its errors are ErrNotALogin, a
// *RefusedError, ErrUnfitName, or any other when Zitadel or the database could
// not be reached.
func (z *Zitadel) Finish(w http.ResponseWriter, r *http.Request, s site.Site) (string, error) {
	a, ok := z.readAttempt(r, s)
	if !ok {
		return "", fmt.Errorf("%w: no login of this browser is under way", ErrNotALogin)
	}
	q := r.URL.Query()
	if subtle.ConstantTimeCompare([]byte(q.Get("state")), []byte(a.State)) != 1 {
		// It may be an older login of this browser, in another tab, which
		// must not end the one under way.
		return "", fmt.Errorf("%w: the state is not this browser's", ErrNotALogin)
	}
	// A login can be finished once, whatever comes of it.
	attemptCookie.clear(w, r)
	back := string(a.Return)

	if answer := q.Get("error"); answer != "" {
		return back, fmt.Errorf("%w: Zitadel answered %s", ErrNotALogin, answer)
	}
	if q.Get("code") == "" {
		return back, fmt.Errorf("%w: no code", ErrNotALogin)
	}
	who, err := z.identify(r, a, q.Get("code"))
	if err != nil {
		return back, err
	}
	sess, err := z.admit(r.Context(), s, who)
	if err != nil {
		// Someone authenticated, so whoever logged in here before may no
		// longer be the one at this browser. That holds too when the database
		// can't tell who they are.
		clearSession(w, r)
		return back, err
	}
	sealed, err := z.sealer.seal(sessionCookie.name, sess)
	if err != nil {
		return back, err
	}
	sessionCookie.set(w, r, sealed)
	markerCookie.set(w, r, "1")
	return back, nil
}

// admit returns the session of who on s, once Edity knows them and lets them
// view it.
func (z *Zitadel) admit(ctx context.Context, s site.Site, who person) (session, error) {
	// The browser carried the scope that asks Zitadel for this organization,
	// and could have changed it. When no scope asks for the person's
	// organization, Zitadel names none, which is refused too.
	if who.OrganizationID != z.organizationID {
		return session{}, &RefusedError{Reason: WrongAccount}
	}
	if !who.emailVerified {
		return session{}, &RefusedError{Reason: EmailUnverified}
	}
	in, err := z.access.SignIn(ctx, access.Account{Issuer: z.issuer, Subject: who.Subject, Name: who.Name})
	if err != nil {
		return session{}, err
	}
	actor := access.Actor{ID: in.PersonID}
	id, err := z.access.FindSite(ctx, s.ID)
	if err != nil && !errors.Is(err, access.ErrNoSite) {
		return session{}, err
	}
	// Nobody has access to a Site that the database doesn't know.
	decision := access.Decision{Reason: access.NoAccess}
	if err == nil {
		if decision, err = z.access.Check(ctx, actor, access.View, access.Site{ID: id}); err != nil {
			return session{}, err
		}
	}
	if !decision.Allowed {
		others, err := z.access.Sites(ctx, actor, access.View)
		if err != nil {
			return session{}, err
		}
		return session{}, &RefusedError{Reason: decision.Reason, NoSites: decision.Reason == access.NoAccess && len(others) == 0}
	}
	now := z.now()
	return session{
		Format: sessionFormat, Purpose: purposeEditing, ID: uuid.New(), Site: id,
		Person: in.PersonID, Account: in.AccountID, Epoch: in.Epoch,
		// A Client with no preferred language in Zitadel has no locale.
		Locale: cmp.Or(who.Locale, s.Locale), SignedIn: now, Expires: now.Add(sessionLifetime),
	}, nil
}

// readAttempt reads the login r's browser started on s, while it lasts.
func (z *Zitadel) readAttempt(r *http.Request, s site.Site) (attempt, bool) {
	var a attempt
	c, err := r.Cookie(attemptCookie.name)
	if err != nil || !z.sealer.open(attemptCookie.name, c.Value, &a) || a.Site != s.ID || !z.now().Before(a.Expires) {
		return attempt{}, false
	}
	return a, true
}

// A person is who logged in, as Zitadel asserts them.
type person struct {
	Subject string `json:"sub"`
	Name    string `json:"name"`
	Locale  string `json:"locale"`
	// OrganizationID is the organization the person belongs to. It is not
	// urn:zitadel:iam:org:id, which repeats the one the login asked for.
	OrganizationID string `json:"urn:zitadel:iam:user:resourceowner:id"`
	// emailVerified tells whether Zitadel has the person's email address, and
	// they confirmed it.
	emailVerified bool
}

// identify exchanges the callback's code and returns who logged in. It reads
// them from userinfo, which asserts what the scopes asked for whatever the
// application's settings, unlike the ID token, which needs them turned on.
func (z *Zitadel) identify(r *http.Request, a attempt, code string) (person, error) {
	provider, err := z.discover(r.Context())
	if err != nil {
		return person{}, err
	}
	ctx := oidc.ClientContext(r.Context(), z.client)
	token, err := z.config(provider, r).Exchange(ctx, code, oauth2.VerifierOption(a.Verifier))
	var refused *oauth2.RetrieveError
	if errors.As(err, &refused) && refused.Response.StatusCode < 500 {
		return person{}, fmt.Errorf("%w: Zitadel refused the code: %w", ErrNotALogin, err)
	}
	if err != nil {
		return person{}, fmt.Errorf("exchanging the code: %w", err)
	}
	raw, _ := token.Extra("id_token").(string)
	id, err := provider.Verifier(&oidc.Config{ClientID: z.clientID}).Verify(ctx, raw)
	if err != nil {
		return person{}, fmt.Errorf("%w: its ID token: %w", ErrNotALogin, err)
	}
	if id.Nonce != a.Nonce {
		return person{}, fmt.Errorf("%w: the ID token's nonce is not this login's", ErrNotALogin)
	}
	info, err := provider.UserInfo(ctx, oauth2.StaticTokenSource(token))
	if err != nil {
		return person{}, fmt.Errorf("reading userinfo: %w", err)
	}
	if info.Subject != id.Subject {
		return person{}, fmt.Errorf("%w: userinfo is about someone else", ErrNotALogin)
	}
	if id.Subject == "" {
		return person{}, fmt.Errorf("%w: its ID token is about no one", ErrNotALogin)
	}
	var who person
	if err := info.Claims(&who); err != nil {
		return person{}, fmt.Errorf("%w: its userinfo: %w", ErrNotALogin, err)
	}
	who.emailVerified = info.Email != "" && info.EmailVerified
	return who, nil
}

// Logout clears the session's cookies. The session itself is only that
// cookie, so there is nothing else to end: Zitadel's own session stays, and
// every login asks the person to authenticate again.
func (z *Zitadel) Logout(w http.ResponseWriter, r *http.Request) {
	clearSession(w, r)
}

// clearSession clears the session's cookies from the browser.
func clearSession(w http.ResponseWriter, r *http.Request) {
	sessionCookie.clear(w, r)
	markerCookie.clear(w, r)
}

// A Session is who a request comes from: a Person signed in on one Site.
type Session struct {
	// Actor is the Person, and Site the Site, as access knows them.
	Actor access.Actor
	Site  uuid.UUID
	// Client is the Person as the Site shows them. One who was erased has no
	// name.
	Client publish.Client
}

// Session returns the session r carries for s. Its error is ErrNoSession when r
// carries none, or one that no longer counts, and any other when the database
// gave no answer. A session is no permission: access has that answer.
func (z *Zitadel) Session(r *http.Request, s site.Site) (Session, error) {
	c, err := r.Cookie(sessionCookie.name)
	if err != nil {
		return Session{}, ErrNoSession
	}
	var sess session
	if !z.sealer.open(sessionCookie.name, c.Value, &sess) || sess.Format != sessionFormat || sess.Purpose != purposeEditing ||
		!z.now().Before(sess.Expires) {
		return Session{}, ErrNoSession
	}
	id, err := z.access.FindSite(r.Context(), s.ID)
	if errors.Is(err, access.ErrNoSite) || err == nil && id != sess.Site {
		return Session{}, ErrNoSession
	}
	if err != nil {
		return Session{}, err
	}
	name, err := z.access.SignedIn(r.Context(), access.Login{PersonID: sess.Person, AccountID: sess.Account, Epoch: sess.Epoch})
	if errors.Is(err, access.ErrSignedOut) {
		return Session{}, ErrNoSession
	}
	if err != nil {
		return Session{}, err
	}
	return Session{
		Actor: access.Actor{ID: sess.Person}, Site: sess.Site, Client: publish.Client{Name: name, Locale: sess.Locale},
	}, nil
}

// ReturnPath is the path on the Site that value names, or the Site's home
// when it could lead anywhere else: browsers read a second slash or a
// backslash after the first as the start of another host. So it is for a path
// under /_edity/, where no page of the Site is: coming back from a login to
// /_edity/login would start another. And for one that goes up: http.Redirect
// and browsers don't agree on where that ends, and http.Redirect goes up from
// within a fragment too.
func ReturnPath(value string) string {
	u, err := url.Parse(value)
	if err != nil || len(value) > maxReturn || !strings.HasPrefix(value, "/") || strings.HasPrefix(value, "//") ||
		strings.Contains(value, `\`) || u.Scheme != "" || u.Host != "" ||
		strings.Contains(u.Path+u.Fragment, "/..") || strings.HasPrefix(path.Clean(u.Path)+"/", "/_edity/") {
		return "/"
	}
	return value
}

// callbackURL is where Zitadel sends the browser back to, on the hostname r
// came to. The request's own scheme says nothing of the browser's: behind
// Cloudflare Tunnel the server sees every request over http.
func callbackURL(r *http.Request) string {
	scheme := "https"
	if !isSecure(r) {
		scheme = "http"
	}
	return scheme + "://" + r.Host + callbackPath
}

// isSecure tells whether the browser reaches the server over https: anywhere
// but on a loopback hostname, as in development.
func isSecure(r *http.Request) bool {
	host := r.Host
	if h, _, err := net.SplitHostPort(host); err == nil {
		host = h
	}
	return !site.IsLoopback(host)
}

// A sealer encrypts and authenticates cookies with the server's key. Each
// cookie's name is its purpose: a value sealed for one opens as no other.
type sealer struct {
	aead cipher.AEAD
}

func (s sealer) seal(purpose string, value any) (string, error) {
	plain, err := json.Marshal(value)
	if err != nil {
		return "", err
	}
	//nolint:gosec // The AEAD makes a random nonce for each value and prepends it.
	return base64.RawURLEncoding.EncodeToString(s.aead.Seal(nil, nil, plain, []byte(purpose))), nil
}

// open reads into value what seal sealed for purpose, and tells whether it
// could.
func (s sealer) open(purpose, sealed string, value any) bool {
	raw, err := base64.RawURLEncoding.DecodeString(sealed)
	if err != nil {
		return false
	}
	plain, err := s.aead.Open(nil, nil, raw, []byte(purpose))
	if err != nil {
		return false
	}
	return json.Unmarshal(plain, value) == nil
}
