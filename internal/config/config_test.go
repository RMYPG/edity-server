package config_test

import (
	"bytes"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/base64"
	"encoding/pem"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/RMYPG/edity-server/internal/config"
)

const sandbox = `{
  "sites": [
    {
      "id": "edity-sandbox",
      "hostnames": ["sandbox.example.com"],
      "githubRepository": "RMYPG/edity-sandbox",
      "locale": "en"
    }
  ]
}`

func TestLoadReadsTheSitesAndThePublisherApp(t *testing.T) {
	key := newKey(t)
	env := validEnv(t)
	env["EDITY_PUBLISHER_GITHUB_APP_PRIVATE_KEY"] = pkcs1(key)

	cfg, err := config.Load(getenv(env))
	if err != nil {
		t.Fatalf("Load: %v", err)
	}

	if cfg.Addr != ":8080" {
		t.Errorf("Addr = %q, want :8080", cfg.Addr)
	}
	if s, ok := cfg.Sites.Lookup("sandbox.example.com"); !ok || s.ID != "edity-sandbox" {
		t.Errorf("Sites.Lookup(sandbox.example.com) = %q, %v, want edity-sandbox", s.ID, ok)
	}
	if cfg.Publisher.ID != 123456 {
		t.Errorf("Publisher.ID = %d, want 123456", cfg.Publisher.ID)
	}
	if !key.Equal(cfg.Publisher.PrivateKey) {
		t.Error("Publisher.PrivateKey is not the key in EDITY_PUBLISHER_GITHUB_APP_PRIVATE_KEY")
	}
}

func TestLoadReadsZitadelAndTheSessionKey(t *testing.T) {
	cfg, err := config.Load(getenv(validEnv(t)))
	if err != nil {
		t.Fatalf("Load: %v", err)
	}

	if cfg.Zitadel.Issuer != "https://zitadel.example.com" {
		t.Errorf("Zitadel.Issuer = %q, want https://zitadel.example.com", cfg.Zitadel.Issuer)
	}
	if cfg.Zitadel.ClientID != "337@edity" {
		t.Errorf("Zitadel.ClientID = %q, want 337@edity", cfg.Zitadel.ClientID)
	}
	if want := []byte("0123456789abcdef0123456789abcdef"); !bytes.Equal(cfg.SessionKey, want) {
		t.Errorf("SessionKey = %q, want %q", cfg.SessionKey, want)
	}
}

// Its database is of no more use at the start than Zitadel: the server runs
// without either.
func TestLoadReadsWhereAccessIsDecidedAndConnectsToNothing(t *testing.T) {
	cfg, err := config.Load(getenv(validEnv(t)))
	if err != nil {
		t.Fatalf("Load: %v", err)
	}

	if cfg.Zitadel.OrganizationID != "410000000000000001" {
		t.Errorf("Zitadel.OrganizationID = %q, want 410000000000000001", cfg.Zitadel.OrganizationID)
	}
	if got := cfg.Database.ConnConfig; got.Host != "database.invalid" || got.User != "edity_runtime" || got.Database != "edity" {
		t.Errorf("Database = %s@%s/%s, want edity_runtime@database.invalid/edity", got.User, got.Host, got.Database)
	}
}

func TestLoadAcceptsAnIssuerOverHTTPOnlyOnLoopback(t *testing.T) {
	env := validEnv(t)
	env["EDITY_ZITADEL_ISSUER"] = "http://localhost:8081"

	cfg, err := config.Load(getenv(env))
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if cfg.Zitadel.Issuer != "http://localhost:8081" {
		t.Errorf("Zitadel.Issuer = %q, want http://localhost:8081", cfg.Zitadel.Issuer)
	}
}

func TestLoadReadsTheRolloutStatusServicesAddress(t *testing.T) {
	for address, want := range map[string]string{
		// Inside the cluster, over plain http.
		"http://site-status.site-status.svc:8080":  "http://site-status.site-status.svc:8080",
		"http://site-status.site-status.svc:8080/": "http://site-status.site-status.svc:8080",
		"https://status.example.com/site-status":   "https://status.example.com/site-status",
		"http://127.0.0.1:8081":                    "http://127.0.0.1:8081",
	} {
		env := validEnv(t)
		env["EDITY_SITE_STATUS_URL"] = address
		cfg, err := config.Load(getenv(env))
		if err != nil {
			t.Fatalf("%s: Load: %v", address, err)
		}
		if cfg.SiteStatus != want {
			t.Errorf("SiteStatus = %q, want %q", cfg.SiteStatus, want)
		}
	}
}

func TestLoadListensOnEdityAddr(t *testing.T) {
	env := validEnv(t)
	env["EDITY_ADDR"] = "127.0.0.1:9000"

	cfg, err := config.Load(getenv(env))
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if cfg.Addr != "127.0.0.1:9000" {
		t.Errorf("Addr = %q, want 127.0.0.1:9000", cfg.Addr)
	}
}

func TestLoadAcceptsAPKCS8PrivateKey(t *testing.T) {
	key := newKey(t)
	der, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		t.Fatal(err)
	}
	env := validEnv(t)
	env["EDITY_PUBLISHER_GITHUB_APP_PRIVATE_KEY"] = string(pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: der}))

	cfg, err := config.Load(getenv(env))
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if !key.Equal(cfg.Publisher.PrivateKey) {
		t.Error("Publisher.PrivateKey is not the key in EDITY_PUBLISHER_GITHUB_APP_PRIVATE_KEY")
	}
}

func TestLoadNamesEveryMissingVariable(t *testing.T) {
	_, err := config.Load(getenv(nil))
	if err == nil {
		t.Fatal("Load accepted an empty environment")
	}
	for _, name := range []string{
		"EDITY_SITES_FILE", "EDITY_PUBLISHER_GITHUB_APP_ID", "EDITY_PUBLISHER_GITHUB_APP_PRIVATE_KEY",
		"EDITY_ZITADEL_ISSUER", "EDITY_ZITADEL_CLIENT_ID", "EDITY_ZITADEL_ORGANIZATION_ID", "EDITY_DATABASE_URL", "EDITY_SESSION_KEY",
		"EDITY_SITE_STATUS_URL",
	} {
		if !strings.Contains(err.Error(), name+": not set") {
			t.Errorf("Load error = %q, want it to say %s is not set", err, name)
		}
	}
}

func TestLoadRejectsABadVariable(t *testing.T) {
	notAKey := "-----BEGIN RSA PRIVATE KEY-----\nc2VjcmV0LWtleS1ieXRlcw==\n-----END RSA PRIVATE KEY-----\n"
	tests := []struct {
		name, variable, value, want string
	}{
		{"missing Sites file", "EDITY_SITES_FILE", filepath.Join(t.TempDir(), "missing.json"), "EDITY_SITES_FILE: open "},
		{"invalid Sites file", "EDITY_SITES_FILE", writeFile(t, `{"sites": []}`), "EDITY_SITES_FILE: the Sites file lists no Sites"},
		{"App ID not a number", "EDITY_PUBLISHER_GITHUB_APP_ID", "edity-publisher", "EDITY_PUBLISHER_GITHUB_APP_ID: not a GitHub App ID"},
		{"App ID zero", "EDITY_PUBLISHER_GITHUB_APP_ID", "0", "EDITY_PUBLISHER_GITHUB_APP_ID: not a GitHub App ID"},
		{"App ID swapped with the key", "EDITY_PUBLISHER_GITHUB_APP_ID", notAKey, "EDITY_PUBLISHER_GITHUB_APP_ID: not a GitHub App ID"},
		{"key not PEM", "EDITY_PUBLISHER_GITHUB_APP_PRIVATE_KEY", "c2VjcmV0LWtleS1ieXRlcw==", "EDITY_PUBLISHER_GITHUB_APP_PRIVATE_KEY: not a PEM private key"},
		{"key not RSA", "EDITY_PUBLISHER_GITHUB_APP_PRIVATE_KEY", notAKey, "EDITY_PUBLISHER_GITHUB_APP_PRIVATE_KEY: not an RSA private key"},
		{"issuer not a URL", "EDITY_ZITADEL_ISSUER", "zitadel.example.com", "EDITY_ZITADEL_ISSUER: not an https URL"},
		{"issuer over http", "EDITY_ZITADEL_ISSUER", "http://zitadel.example.com", "EDITY_ZITADEL_ISSUER: not an https URL"},
		{"issuer with a query", "EDITY_ZITADEL_ISSUER", "https://zitadel.example.com?a=b", "EDITY_ZITADEL_ISSUER: not an https URL"},
		{"issuer with a trailing slash", "EDITY_ZITADEL_ISSUER", "https://zitadel.example.com/", "EDITY_ZITADEL_ISSUER: ends with a slash"},
		{"session key not base64", "EDITY_SESSION_KEY", "c2VjcmV0LWtleS1ieXRlcw==!", "EDITY_SESSION_KEY: not 32 bytes in base64"},
		{"session key too short", "EDITY_SESSION_KEY", "c2VjcmV0LWtleS1ieXRlcw==", "EDITY_SESSION_KEY: not 32 bytes in base64"},
		{"organization that is a name", "EDITY_ZITADEL_ORGANIZATION_ID", "Edity People", "EDITY_ZITADEL_ORGANIZATION_ID: not an organization's ID"},
		{"organization with a scope after it", "EDITY_ZITADEL_ORGANIZATION_ID", "41 openid", "EDITY_ZITADEL_ORGANIZATION_ID: not an organization's ID"},
		{"database without a verified certificate", "EDITY_DATABASE_URL", "postgres://edity:c2VjcmV0@db.example.com/edity", "EDITY_DATABASE_URL: does not verify the server's certificate"},
		{"status address with no scheme", "EDITY_SITE_STATUS_URL", "site-status.site-status.svc:8080", "EDITY_SITE_STATUS_URL: not an http or https URL"},
		{"status address with no host", "EDITY_SITE_STATUS_URL", "http:///v1", "EDITY_SITE_STATUS_URL: not an http or https URL"},
		{"status address over another scheme", "EDITY_SITE_STATUS_URL", "ftp://site-status.site-status.svc", "EDITY_SITE_STATUS_URL: not an http or https URL"},
		{"status address with credentials", "EDITY_SITE_STATUS_URL", "http://user:pass@site-status.site-status.svc", "EDITY_SITE_STATUS_URL: not an http or https URL"},
		{"status address with a query", "EDITY_SITE_STATUS_URL", "http://site-status.site-status.svc?site=x", "EDITY_SITE_STATUS_URL: not an http or https URL"},
		{"status address with a fragment", "EDITY_SITE_STATUS_URL", "http://site-status.site-status.svc#x", "EDITY_SITE_STATUS_URL: not an http or https URL"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			env := validEnv(t)
			env[tt.variable] = tt.value

			_, err := config.Load(getenv(env))
			if err == nil {
				t.Fatalf("Load accepted %s=%q", tt.variable, tt.value)
			}
			if !strings.Contains(err.Error(), tt.want) {
				t.Errorf("Load error = %q, want it to mention %q", err, tt.want)
			}
			if strings.Contains(err.Error(), "c2VjcmV0") {
				t.Errorf("Load error = %q leaks the private key", err)
			}
		})
	}
}

func validEnv(t *testing.T) map[string]string {
	t.Helper()
	return map[string]string{
		"EDITY_SITES_FILE":                       writeFile(t, sandbox),
		"EDITY_PUBLISHER_GITHUB_APP_ID":          "123456",
		"EDITY_PUBLISHER_GITHUB_APP_PRIVATE_KEY": pkcs1(newKey(t)),
		"EDITY_ZITADEL_ISSUER":                   "https://zitadel.example.com",
		"EDITY_ZITADEL_CLIENT_ID":                "337@edity",
		"EDITY_ZITADEL_ORGANIZATION_ID":          "410000000000000001",
		"EDITY_DATABASE_URL":                     "postgres://edity_runtime@database.invalid/edity?sslmode=verify-full",
		"EDITY_SESSION_KEY":                      base64.StdEncoding.EncodeToString([]byte("0123456789abcdef0123456789abcdef")),
		"EDITY_SITE_STATUS_URL":                  "http://site-status.site-status.svc:8080",
	}
}

func getenv(env map[string]string) func(string) string {
	return func(name string) string { return env[name] }
}

func writeFile(t *testing.T, content string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "sites.json")
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func newKey(t *testing.T) *rsa.PrivateKey {
	t.Helper()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	return key
}

// pkcs1 encodes key the way GitHub hands out App private keys.
func pkcs1(key *rsa.PrivateKey) string {
	return string(pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(key)}))
}

func TestDatabaseReadsAnAddressItCanTrust(t *testing.T) {
	for address, host := range map[string]string{
		"postgres://edity_runtime:secret@db.example.com/edity?sslmode=verify-full": "db.example.com",
		"postgresql://edity_runtime@127.0.0.1:5433/edity":                          "127.0.0.1",
		"postgres://edity_runtime@/edity?host=/run/postgresql":                     "/run/postgresql",
	} {
		cfg, err := config.Database(getenv(map[string]string{"EDITY_DATABASE_URL": address}))
		if err != nil || cfg.ConnConfig.Host != host || cfg.ConnConfig.User != "edity_runtime" || cfg.ConnConfig.Database != "edity" {
			t.Errorf("%s: got %+v, %v", address, cfg, err)
		}
	}
}

func TestDatabaseRefusesAnAddressWithoutQuotingIt(t *testing.T) {
	const unverified = "does not verify the server's certificate"
	for address, want := range map[string]string{
		"": "not set",
		"postgres://edity:s3cret@db.example.com/edity":                                                 unverified,
		"postgres://edity:s3cret@db.example.com/edity?sslmode=disable":                                 unverified,
		"postgres://edity:s3cret@db.example.com/edity?sslmode=require":                                 unverified,
		"postgres://edity:s3cret@localhost,db.example.com/edity":                                       unverified,
		"postgres://edity:s3cret@db.example.com/edity?sslmode=s3cret-mode":                             "sslmode is invalid",
		"postgres://edity:s3cret@db.example.com/edity?sslmode=verify-full&sslrootcert=/nowhere/ca.crt": "/nowhere/ca.crt",
		"postgres://edity:s3cret@db.example.com:s3cret/edity":                                          "not a postgres:// URL",
		"https://edity:s3cret@db.example.com/edity":                                                    "not a postgres:// URL",
		"host=db.example.com password=s3cret":                                                          "not a postgres:// URL",
	} {
		_, err := config.Database(getenv(map[string]string{"EDITY_DATABASE_URL": address}))
		if err == nil || !strings.HasPrefix(err.Error(), "EDITY_DATABASE_URL: ") || !strings.Contains(err.Error(), want) || strings.Contains(err.Error(), "s3cret") {
			t.Errorf("%s: got %v, want %q", address, err, want)
		}
	}
}

func TestIssuerIsCheckedAsLoadChecksIt(t *testing.T) {
	for issuer, want := range map[string]string{
		"https://zitadel.example.com":  "",
		"":                             "not set",
		"http://zitadel.example.com":   "not an https URL",
		"https://zitadel.example.com/": "ends with a slash",
	} {
		got, err := config.Issuer(getenv(map[string]string{"EDITY_ZITADEL_ISSUER": issuer}))
		if want == "" && (err != nil || got != issuer) || want != "" && (err == nil || !strings.Contains(err.Error(), want)) {
			t.Errorf("%q: got %q, %v, want the error %q", issuer, got, err, want)
		}
	}
}
