package login_test

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/RMYPG/edity-server/internal/access"
	"github.com/RMYPG/edity-server/internal/login"
	"github.com/RMYPG/edity-server/internal/oidctest"
	"github.com/RMYPG/edity-server/internal/site"
	"github.com/jackc/pgx/v5/pgxpool"
)

// people is an access that these tests never ask anything.
func people(t *testing.T) *access.Access {
	t.Helper()
	database, err := pgxpool.New(t.Context(), "postgres://edity_runtime@database.invalid/edity")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(database.Close)
	return access.New(database)
}

// A login can queue behind another that is stuck on Zitadel for longer than its
// browser waits. It still gives up when its own request ends.
func TestALoginBehindAStuckOneGivesUpWithItsRequest(t *testing.T) {
	z := oidctest.New(t, "337@edity")
	z.HangDiscovery = true
	zitadel, err := login.New(login.Options{
		Issuer: z.Issuer(), ClientID: "337@edity", Key: []byte("0123456789abcdef0123456789abcdef"), OrganizationID: "41", Access: people(t),
	})
	if err != nil {
		t.Fatal(err)
	}
	start := func(ctx context.Context) error {
		r := httptest.NewRequestWithContext(ctx, http.MethodGet, "https://example.com/_edity/login", nil)
		_, err := zitadel.Start(httptest.NewRecorder(), r, site.Site{ID: "edity-sandbox"})
		return err
	}
	stuck, unstick := context.WithCancel(t.Context())
	defer unstick()
	go func() { _ = start(stuck) }()
	for deadline := time.Now().Add(5 * time.Second); z.Hanging() == 0; time.Sleep(time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("no call reached the fake Zitadel")
		}
	}

	ctx, cancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
	defer cancel()
	answered := make(chan error, 1)
	go func() { answered <- start(ctx) }()

	select {
	case err := <-answered:
		if err == nil {
			t.Error("the login started without Zitadel's endpoints")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the login is still waiting for the stuck one, long after its request ended")
	}
}

func TestNewRefusesToRunWithoutWhatDecidesWhoGetsIn(t *testing.T) {
	key := []byte("0123456789abcdef0123456789abcdef")
	for name, options := range map[string]login.Options{
		"no organization": {Key: key, Access: people(t)},
		"no database":     {Key: key, OrganizationID: "41"},
	} {
		if _, err := login.New(options); err == nil || !strings.Contains(err.Error(), "is missing") {
			t.Errorf("%s: New = %v, want an error about what is missing", name, err)
		}
	}
}
