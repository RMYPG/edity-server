package server

import (
	"errors"
	"log/slog"
	"net/http"

	"github.com/RMYPG/edity-server/internal/access"
	"github.com/RMYPG/edity-server/internal/login"
	"github.com/RMYPG/edity-server/internal/site"
)

// Login logs Clients in on a Site. *login.Zitadel is one.
type Login interface {
	// Start begins a login on s and returns where to send the browser to log
	// in.
	Start(w http.ResponseWriter, r *http.Request, s site.Site) (string, error)
	// Finish ends a login on s, sets the session's cookies and returns where
	// on the Site to send the browser back to. With an error it returns that
	// too when it knows it, and otherwise nothing.
	Finish(w http.ResponseWriter, r *http.Request, s site.Site) (string, error)
	// Logout clears the session's cookies.
	Logout(w http.ResponseWriter, r *http.Request)
}

type loginHandler struct {
	login  Login
	gate   gate
	logger *slog.Logger
}

// start answers GET /_edity/login.
func (h *loginHandler) start(w http.ResponseWriter, r *http.Request) {
	s, _ := site.FromContext(r.Context())
	to, err := h.login.Start(w, r, s)
	if err != nil {
		h.unavailable(w, r, s, r.URL.Query().Get("return"), err)
		return
	}
	http.Redirect(w, r, to, http.StatusFound) //nolint:gosec // Zitadel's own login, from its discovery document.
}

// page answers GET /_edity/api/continue. It reads nothing of the request but
// the path to go back to, and says nothing about the session, so it may be
// asked for from any site.
func (h *loginHandler) page(w http.ResponseWriter, r *http.Request) {
	writePage(w, http.StatusOK, r.URL.Query().Get("return"), nil)
}

// finish answers GET /_edity/api/auth/callback. A login that didn't work out
// gets the page to continue from too: whoever comes back to a login that was
// already finished may well have a session.
func (h *loginHandler) finish(w http.ResponseWriter, r *http.Request) {
	s, _ := site.FromContext(r.Context())
	to, err := h.login.Finish(w, r, s)
	var refused *login.RefusedError
	switch {
	case errors.As(err, &refused):
		h.refused(r, s, err)
		message := refusals[refused.Reason]
		if refused.NoSites {
			message = words{"Todavía no tienes ninguna web.", "You have no Sites yet."}
		}
		code := " (" + string(refused.Reason) + ")"
		writePage(w, http.StatusForbidden, to, &words{message.ES + code, message.EN + code})
	case errors.Is(err, login.ErrUnfitName):
		h.refused(r, s, err)
		writePage(w, http.StatusForbidden, to, &words{
			"Tu cuenta no tiene un nombre que se pueda mostrar a otras personas: tiene que arreglarlo quien mantiene tu web.",
			"Your account has no name that can be shown to other people: the Developer has to fix it.",
		})
	case errors.Is(err, login.ErrNotALogin):
		h.refused(r, s, err)
		writePage(w, http.StatusBadRequest, to, &words{
			"Este inicio de sesión ya no sirve: ha caducado, se canceló o ya se había usado.",
			"This sign-in no longer works: it expired, was cancelled or had already been used.",
		})
	case err != nil:
		h.unavailable(w, r, s, to, err)
	default:
		http.Redirect(w, r, to, http.StatusSeeOther) //nolint:gosec // login.Zitadel only returns a path on the Site.
	}
}

// logout answers POST /_edity/api/auth/logout.
func (h *loginHandler) logout(w http.ResponseWriter, r *http.Request) {
	s, _ := site.FromContext(r.Context())
	if !fromSite(r, s) {
		http.Error(w, "The request does not come from the Site's own origin.", http.StatusForbidden)
		return
	}
	h.login.Logout(w, r)
	w.WriteHeader(http.StatusNoContent)
}

// refusals say each Reason a login is refused for in words, since the answer is
// a page that whoever logged in reads. The code after them is for the Developer
// they tell.
var refusals = map[access.Reason]words{
	access.PermissionDenied: {"Tienes acceso a esta web, pero no para verla.", "You have access to this Site, but not to view it."},
	access.Expired:          {"Tu acceso a esta web ha terminado.", "Your access to this Site has ended."},
	access.NoAccess:         {"No tienes acceso a esta web.", "You have no access to this Site."},
	login.WrongAccount:      {"Esta cuenta no es de Edity: entra con otra.", "This account is not one of Edity's: log in with another."},
	login.EmailUnverified: {
		"Tu dirección de correo aún no está confirmada. Confírmala y vuelve a entrar.",
		"Your email address is not confirmed yet. Confirm it, then log in again.",
	},
}

// session answers GET /_edity/api/session. The Editor asks before it starts, so
// it is for those who may edit, and tells the others why they may not. Whoever
// may edit but not publish learns that here too.
func (h *loginHandler) session(w http.ResponseWriter, r *http.Request) {
	s, _ := site.FromContext(r.Context())
	if !getFromSite(r, s) {
		http.Error(w, "The request does not come from the Site's own origin.", http.StatusForbidden)
		return
	}
	who, ok := h.gate.session(w, r, s)
	if !ok {
		return
	}
	may, err := h.gate.access.CheckAll(r.Context(), who.Actor, who.Site)
	if err != nil {
		h.gate.refuse(w, r, s, &deniedError{err: err})
		return
	}
	// It tells who this browser is logged in as, so no cache may keep it.
	w.Header().Set("Cache-Control", "no-store")
	if !may.Edit.Allowed {
		h.gate.logRefused(r, s, may.Edit.Reason)
		// The Editor has no session to take the language from.
		writeJSON(w, http.StatusForbidden, struct {
			Reason access.Reason `json:"reason"`
			Locale string        `json:"locale"`
		}{may.Edit.Reason, who.Client.Locale})
		return
	}
	writeJSON(w, http.StatusOK, struct {
		Name        string          `json:"name"`
		Locale      string          `json:"locale"`
		Site        string          `json:"site"`
		Permissions []access.Action `json:"permissions"`
		// Reason is why they may not publish, and left out when they may.
		Reason access.Reason `json:"reason,omitempty"`
	}{who.Client.Name, who.Client.Locale, s.ID, may.Allowed(), may.Publish.Reason})
}

// refused logs why a login got no session.
func (h *loginHandler) refused(r *http.Request, s site.Site, err error) {
	h.logger.LogAttrs(r.Context(), slog.LevelInfo, "login refused", slog.String("site", s.ID), slog.String("reason", err.Error()))
}

// unavailable answers a login that Zitadel or the database could not take
// further for now, with the page to continue from to back.
func (h *loginHandler) unavailable(w http.ResponseWriter, r *http.Request, s site.Site, back string, err error) {
	h.logger.LogAttrs(r.Context(), slog.LevelError, "login failed", slog.String("site", s.ID), slog.String("error", err.Error()))
	writePage(w, http.StatusServiceUnavailable, back, &words{
		"Ahora mismo no se puede iniciar sesión. Vuelve a intentarlo dentro de un rato.",
		"The login can't go on for now: log in again later.",
	})
}
