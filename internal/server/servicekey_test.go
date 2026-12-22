package server_test

import (
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/RMYPG/edity-server/internal/config"
	"github.com/RMYPG/edity-server/internal/oidctest"
)

// A mountedSecret is a directory as the kubelet mounts a Secret: key.json is a
// link into ..data, itself a link the kubelet replaces when the Secret
// changes.
type mountedSecret struct {
	t       *testing.T
	dir     string
	version string
}

func mountSecret(t *testing.T) *mountedSecret {
	t.Helper()
	return &mountedSecret{t: t, dir: t.TempDir()}
}

func (m *mountedSecret) path() string { return filepath.Join(m.dir, "key.json") }

// set makes content the Secret's key.json, and removes what was there.
func (m *mountedSecret) set(content string) {
	m.t.Helper()
	version, err := os.MkdirTemp(m.dir, "..version")
	if err != nil {
		m.t.Fatal(err)
	}
	next := filepath.Join(m.dir, "..data_tmp")
	for _, err := range []error{
		os.WriteFile(filepath.Join(version, "key.json"), []byte(content), 0o600),
		os.Symlink(filepath.Base(version), next),
		os.Rename(next, filepath.Join(m.dir, "..data")),
	} {
		if err != nil {
			m.t.Fatal(err)
		}
	}
	if m.version == "" {
		err = os.Symlink(filepath.Join("..data", "key.json"), m.path())
	} else {
		err = os.RemoveAll(m.version)
	}
	if err != nil {
		m.t.Fatal(err)
	}
	m.version = version
}

func newServiceKey(t *testing.T) *rsa.PrivateKey {
	t.Helper()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	return key
}

func pemKey(t *testing.T, key *rsa.PrivateKey) string {
	t.Helper()
	der, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		t.Fatal(err)
	}
	return string(pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: der}))
}

// keyFile is key.json as zitadel-reconciler's service-users job writes it.
func keyFile(t *testing.T, id string, key *rsa.PrivateKey) string {
	t.Helper()
	b, err := json.Marshal(map[string]string{
		"type": "serviceaccount", "keyId": id, "key": pemKey(t, key),
		"expirationDate": "2026-12-23T07:00:00Z", "userId": oidctest.ServiceUserID,
	})
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// newMountedKeyTest is a loginTest whose server reads the service user's key
// from path, as its configuration has it.
func newMountedKeyTest(t *testing.T, path string) *loginTest {
	t.Helper()
	sites := filepath.Join(t.TempDir(), "sites.json")
	if err := os.WriteFile(sites, []byte(twoSites), 0o600); err != nil {
		t.Fatal(err)
	}
	env := map[string]string{
		"EDITY_SITES_FILE":                       sites,
		"EDITY_PUBLISHER_GITHUB_APP_ID":          "1",
		"EDITY_PUBLISHER_GITHUB_APP_PRIVATE_KEY": pemKey(t, oidctest.ServiceKey()),
		"EDITY_ZITADEL_ISSUER":                   "https://zitadel.example.com",
		"EDITY_ZITADEL_CLIENT_ID":                clientID,
		"EDITY_ZITADEL_PROJECT_ID":               oidctest.ProjectID,
		"EDITY_ZITADEL_SERVICE_KEY_FILE":         path,
		"EDITY_SESSION_KEY":                      base64.StdEncoding.EncodeToString(sessionKey),
		"EDITY_SITE_STATUS_URL":                  "http://site-status.example.com",
	}
	cfg, err := config.Load(func(name string) string { return env[name] })
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	lt := newLoginTest(t)
	lt.serviceUser = cfg.Zitadel.ServiceUser
	lt.start()
	return lt
}

func TestAPublishUsesAReplacedServiceKeyWithoutARestart(t *testing.T) {
	for name, next := range map[string]func(*loginTest){
		"once the access token expires":  func(lt *loginTest) { lt.now = lt.now.Add(oidctest.AccessTokenLifetime + time.Minute) },
		"once Zitadel refuses the token": func(lt *loginTest) { lt.zitadel.RevokeAccessTokens() },
	} {
		t.Run(name, func(t *testing.T) {
			secret := mountSecret(t)
			secret.set(keyFile(t, oidctest.ServiceKeyID, oidctest.ServiceKey()))
			lt := newMountedKeyTest(t, secret.path())
			b := lt.withRole()
			if rec := b.publish(); rec.Code != http.StatusAccepted {
				t.Fatalf("with the first key: status = %d, want %d: %s", rec.Code, http.StatusAccepted, rec.Body)
			}

			replacement := newServiceKey(t)
			secret.set(keyFile(t, "360000000000000004", replacement))
			lt.zitadel.SetServiceKey("360000000000000004", replacement)
			next(lt)

			if rec := b.publish(); rec.Code != http.StatusAccepted {
				t.Errorf("with the second key: status = %d, want %d: %s\n%s", rec.Code, http.StatusAccepted, rec.Body, lt.logs)
			}
			if got := lt.zitadel.AccessTokensIssued(); got != 2 {
				t.Errorf("%d access tokens issued, want one with each key", got)
			}
		})
	}
}

func TestWithoutAUsableServiceKeyLoginsGoOnAndPublishRecoversWhenItComes(t *testing.T) {
	good := keyFile(t, oidctest.ServiceKeyID, oidctest.ServiceKey())
	bad := map[string]struct{ content, logged string }{
		"missing":   {logged: "no such file"},
		"empty":     {content: "\n", logged: "empty"},
		"cut short": {content: good[:len(good)/2], logged: "not a Zitadel service user's JSON key"},
		"expired":   {content: keyFile(t, "360000000000000001", newServiceKey(t)), logged: "with the key 360000000000000001: HTTP 400"},
	}
	// What ends the first access token, when the key was good at start.
	later := map[string]func(*loginTest){
		"at start":                       nil,
		"once the access token expires":  func(lt *loginTest) { lt.now = lt.now.Add(oidctest.AccessTokenLifetime + time.Minute) },
		"once Zitadel refuses the token": func(lt *loginTest) { lt.zitadel.RevokeAccessTokens() },
	}
	for name, c := range bad {
		for when, endToken := range later {
			atStart := endToken == nil
			t.Run(name+" "+when, func(t *testing.T) {
				secret := mountSecret(t)
				spoil := func() {
					if c.content != "" {
						secret.set(c.content)
					} else if err := os.RemoveAll(secret.path()); err != nil {
						t.Fatal(err)
					}
				}
				if atStart {
					spoil()
				} else {
					secret.set(good)
				}
				lt := newMountedKeyTest(t, secret.path())
				b := lt.withRole()
				if !atStart {
					if rec := b.publish(); rec.Code != http.StatusAccepted {
						t.Fatalf("with the key: status = %d, want %d: %s", rec.Code, http.StatusAccepted, rec.Body)
					}
					spoil()
					endToken(lt)
				}
				before := lt.publisher.calls()

				rec := b.publish()

				if rec.Code != http.StatusServiceUnavailable {
					t.Fatalf("status = %d, want %d: %s", rec.Code, http.StatusServiceUnavailable, rec.Body)
				}
				if lt.publisher.calls() != before {
					t.Error("the Publish was committed")
				}
				sessionKept(t, b, rec)
				if !strings.Contains(lt.logs.String(), c.logged) {
					t.Errorf("the log does not say %q:\n%s", c.logged, lt.logs)
				}
				if rec := lt.browser("sandbox.example.com").logIn(ana, "/_edity/login"); rec.Code != http.StatusSeeOther {
					t.Errorf("a login: status = %d, want %d: %s", rec.Code, http.StatusSeeOther, rec.Body)
				}

				// A missing file leaves no link for the kubelet to replace.
				if c.content == "" {
					secret = &mountedSecret{t: t, dir: secret.dir}
				}
				secret.set(good)
				if rec := b.publish(); rec.Code != http.StatusAccepted {
					t.Errorf("once the key is there: status = %d, want %d: %s", rec.Code, http.StatusAccepted, rec.Body)
				}
				for _, leak := range []string{"PRIVATE KEY", "MII"} {
					if strings.Contains(lt.logs.String(), leak) || strings.Contains(rec.Body.String(), leak) {
						t.Error("the private key is in the log or in the answer")
					}
				}
			})
		}
	}
}

// The key is needed only for a new access token, so a Secret emptied by
// mistake stops nothing until the token expires.
func TestAPublishGoesOnWithItsAccessTokenWhileTheKeyIsGone(t *testing.T) {
	secret := mountSecret(t)
	secret.set(keyFile(t, oidctest.ServiceKeyID, oidctest.ServiceKey()))
	lt := newMountedKeyTest(t, secret.path())
	b := lt.withRole()
	b.publish()
	secret.set("")

	if rec := b.publish(); rec.Code != http.StatusAccepted {
		t.Errorf("status = %d, want %d: %s", rec.Code, http.StatusAccepted, rec.Body)
	}
}
