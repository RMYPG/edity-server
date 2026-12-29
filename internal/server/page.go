package server

import (
	"bytes"
	"crypto/sha256"
	_ "embed"
	"encoding/base64"
	"html/template"
	"net/http"

	"github.com/RMYPG/edity-server/internal/login"
)

// The page to continue from, where someone chooses what comes next: go on with
// the session they have, sign in, or sign out. It is one page for everyone. The
// server can't tell who arrives, since the session's cookie doesn't come along
// from another site, so the page's own script asks for the session.
var (
	//go:embed continue.html
	continueHTML string
	//go:embed continue.css
	continueCSS string
	//go:embed continue.js
	continueJS string

	continuePage = template.Must(template.New("continue").Parse(continueHTML))
	// Nothing runs or shows but the page's own script and style, it calls
	// nothing but the Site, and no page can frame it.
	continuePolicy = "default-src 'none'; script-src " + sourceHash(continueJS) + "; style-src " + sourceHash(continueCSS) +
		"; connect-src 'self'; base-uri 'none'; form-action 'none'; frame-ancestors 'none'"
)

// sourceHash names an inline script or style in a content security policy.
func sourceHash(source string) string {
	sum := sha256.Sum256([]byte(source))
	return "'sha256-" + base64.StdEncoding.EncodeToString(sum[:]) + "'"
}

// words are one text in each language the page speaks, those of the Editor.
type words struct{ ES, EN string }

// writePage answers with the page to continue from, which leads to the path
// back on the Site. problem is what it says first, unless it is nil.
func writePage(w http.ResponseWriter, status int, back string, problem *words) {
	var page bytes.Buffer
	err := continuePage.Execute(&page, struct {
		Style   template.CSS
		Script  template.JS
		Return  string
		Problem *words
	}{template.CSS(continueCSS), template.JS(continueJS), login.ReturnPath(back), problem}) //nolint:gosec // The page's own files.
	if err != nil {
		http.Error(w, http.StatusText(http.StatusInternalServerError), http.StatusInternalServerError)
		return
	}
	h := w.Header()
	h.Set("Content-Type", "text/html; charset=utf-8")
	h.Set("Cache-Control", "no-store")
	h.Set("Content-Security-Policy", continuePolicy)
	h.Set("X-Frame-Options", "DENY")
	h.Set("X-Content-Type-Options", "nosniff")
	h.Set("X-Robots-Tag", "noindex")
	// A callback's address holds its code, which no other page has to see.
	h.Set("Referrer-Policy", "strict-origin")
	w.WriteHeader(status)
	_, _ = w.Write(page.Bytes())
}
