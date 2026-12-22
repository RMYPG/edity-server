package main

import (
	"bytes"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"testing"

	"github.com/RMYPG/edity-server/internal/login"
)

func TestTheServerBoundsEveryPhaseOfAConnection(t *testing.T) {
	srv := httpServer(":0", http.NotFoundHandler(), slog.New(slog.NewTextHandler(io.Discard, nil)))

	// A zero timeout means none: a client that sends its headers and then
	// withholds the body, or keeps a connection idle, would hold it forever.
	for name, timeout := range map[string]int64{
		"ReadHeaderTimeout": int64(srv.ReadHeaderTimeout),
		"ReadTimeout":       int64(srv.ReadTimeout),
		"WriteTimeout":      int64(srv.WriteTimeout),
		"IdleTimeout":       int64(srv.IdleTimeout),
	} {
		if timeout <= 0 {
			t.Errorf("%s is not set", name)
		}
	}
	if srv.ReadTimeout < srv.ReadHeaderTimeout {
		t.Errorf("ReadTimeout %v is shorter than ReadHeaderTimeout %v", srv.ReadTimeout, srv.ReadHeaderTimeout)
	}
}

func TestTheServerSaysAtStartThatItHasNoServiceKey(t *testing.T) {
	for name, c := range map[string]struct {
		err  error
		want bool
	}{
		"with a key":    {},
		"without a key": {err: errors.New("/var/run/key.json: empty"), want: true},
	} {
		var logs bytes.Buffer

		warnWithoutServiceKey(slog.New(slog.NewTextHandler(&logs, nil)), func() (login.ServiceUser, error) { return login.ServiceUser{}, c.err })

		if got := strings.Contains(logs.String(), "/var/run/key.json: empty"); got != c.want {
			t.Errorf("%s: the log is %q", name, logs.String())
		}
	}
}
