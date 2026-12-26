package server

import (
	"context"
	"errors"
	"log/slog"
	"net/http"

	"github.com/RMYPG/edity-server/internal/access"
	"github.com/RMYPG/edity-server/internal/login"
	"github.com/RMYPG/edity-server/internal/site"
)

// Sessions tells who a request comes from. *login.Zitadel is one.
type Sessions interface {
	// Session returns the session r carries for s. Its error is
	// login.ErrNoSession when r carries none that counts, and any other when it
	// could not tell.
	Session(r *http.Request, s site.Site) (login.Session, error)
}

// NoSessions is Sessions for a server no Client can log in to: no request
// has a session.
type NoSessions struct{}

// Session returns login.ErrNoSession.
func (NoSessions) Session(*http.Request, site.Site) (login.Session, error) {
	return login.Session{}, login.ErrNoSession
}

// Access decides what an Actor may do. *access.Access is one, and nothing else
// is asked.
type Access interface {
	// Check's error means that it could not tell, which is no permission.
	Check(ctx context.Context, actor access.Actor, action access.Action, target access.Target) (access.Decision, error)
}

// A gate lets in the requests of a Person who may do what they ask, and answers
// the others. It asks at every request, so access that was removed stops the
// next one, however long the session still lasts.
type gate struct {
	sessions Sessions
	access   Access
	logger   *slog.Logger
}

// session returns who r comes from. It answers r when there is no session, or
// when that can't be told, and returns false.
func (g gate) session(w http.ResponseWriter, r *http.Request, s site.Site) (login.Session, bool) {
	who, err := g.sessions.Session(r, s)
	if errors.Is(err, login.ErrNoSession) {
		http.Error(w, "No session: log in.", http.StatusUnauthorized)
		return login.Session{}, false
	}
	if err != nil {
		g.refuse(w, r, s, &deniedError{err: err})
		return login.Session{}, false
	}
	return who, true
}

// enter is session for a Person who may do action on s. It answers r when they
// may not.
func (g gate) enter(w http.ResponseWriter, r *http.Request, s site.Site, action access.Action) (login.Session, bool) {
	who, ok := g.session(w, r, s)
	if !ok {
		return login.Session{}, false
	}
	if err := g.check(r.Context(), who, action, access.Site{ID: who.Site}); err != nil {
		g.refuse(w, r, s, err)
		return login.Session{}, false
	}
	return who, true
}

// check returns a *deniedError unless who may do action on target now.
func (g gate) check(ctx context.Context, who login.Session, action access.Action, target access.Target) error {
	decision, err := g.access.Check(ctx, who.Actor, action, target)
	if err != nil {
		return &deniedError{err: err}
	}
	if !decision.Allowed {
		return &deniedError{reason: decision.Reason}
	}
	return nil
}

// A deniedError is something a Person may not do, for reason, or err when there
// was no answer.
type deniedError struct {
	reason access.Reason
	err    error
}

func (e *deniedError) Error() string {
	if e.err != nil {
		return "whether the Person may do it is unknown: " + e.err.Error()
	}
	return "the Person may not do it: " + string(e.reason)
}

func (e *deniedError) Unwrap() error { return e.err }

// refuse answers r with why: 403 with its Reason, or 503 when there was no
// answer. Either way the session stays, since access can come back.
func (g gate) refuse(w http.ResponseWriter, r *http.Request, s site.Site, why error) {
	var denied *deniedError
	if errors.As(why, &denied) && denied.err == nil {
		g.logger.LogAttrs(r.Context(), slog.LevelInfo, "access refused", slog.String("site", s.ID), slog.String("reason", string(denied.reason)))
		writeRefusal(w, refusals[denied.reason], denied.reason)
		return
	}
	g.logger.LogAttrs(r.Context(), slog.LevelError, "access check failed", slog.String("site", s.ID), slog.String("error", why.Error()))
	http.Error(w, "Whether you may do this can't be told for now: try again later.", http.StatusServiceUnavailable)
}

// refusals say each Reason in words, for whoever reads the answer itself, as a
// Client refused at the login does.
var refusals = map[access.Reason]string{
	access.Paused:           "Editing and publishing are paused on this Site.",
	access.PermissionDenied: "You have access to this Site, but not for this.",
	access.Expired:          "Your access to this Site has ended.",
	access.NoAccess:         "You have no access to this Site.",
	login.WrongAccount:      "This account is not one of Edity's: log in with another.",
	login.EmailUnverified:   "Your email address is not confirmed yet. Confirm it, then log in again.",
}

// writeRefusal answers 403 with message and, in brackets, the Reason's code.
func writeRefusal(w http.ResponseWriter, message string, reason access.Reason) {
	http.Error(w, message+" ("+string(reason)+")", http.StatusForbidden)
}
