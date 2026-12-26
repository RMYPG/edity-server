// Package config reads the server's configuration from its environment:
//
//   - EDITY_ADDR, the address to listen on, ":8080" by default
//   - EDITY_SITES_FILE, the path of the Sites file
//   - EDITY_PUBLISHER_GITHUB_APP_ID and EDITY_PUBLISHER_GITHUB_APP_PRIVATE_KEY,
//     the edity-publisher GitHub App's ID and PEM private key
//   - EDITY_ZITADEL_ISSUER and EDITY_ZITADEL_CLIENT_ID, the Zitadel instance
//     Clients log in through and the server's OIDC client on it
//   - EDITY_ZITADEL_ORGANIZATION_ID, the organization on it that holds the
//     accounts of Edity's people, the only ones let in
//   - EDITY_DATABASE_URL, the address of Edity's database, with the role to
//     connect as
//   - EDITY_SESSION_KEY, the key that seals Clients' sessions, 32 bytes in
//     base64
//   - EDITY_SITE_STATUS_URL, the address of the platform's rollout status
//     service, which tells whether each Site runs a Release
//
// The subcommands read only what they need: EDITY_DATABASE_URL and
// EDITY_ZITADEL_ISSUER.
package config

import (
	"bytes"
	"crypto/rsa"
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"encoding/pem"
	"errors"
	"fmt"
	"net/url"
	"os"
	"regexp"
	"strconv"
	"strings"

	"github.com/RMYPG/edity-server/internal/site"
	"github.com/jackc/pgx/v5/pgxpool"
)

// Config is what the server needs to start.
type Config struct {
	// Addr is the address the server listens on.
	Addr  string
	Sites *site.Registry
	// Publisher is the edity-publisher GitHub App, which commits each Publish.
	Publisher GitHubApp
	// Zitadel is where Clients log in.
	Zitadel Zitadel
	// Database is how to connect to Edity's database, which knows who may do
	// what.
	Database *pgxpool.Config
	// SessionKey seals Clients' sessions. Restarting the server with the same
	// key keeps them.
	SessionKey []byte
	// SiteStatus is the address of the platform's rollout status service,
	// such as http://site-status.site-status.svc:8080, with no trailing
	// slash. It is read-only and takes no credentials.
	SiteStatus string
}

// Zitadel is the server's OIDC client on a Zitadel instance, and whose accounts
// it lets in.
type Zitadel struct {
	// Issuer is the instance's URL.
	Issuer   string
	ClientID string
	// OrganizationID is the organization that holds the accounts of Edity's
	// people.
	OrganizationID string
}

// GitHubApp holds the credentials of a GitHub App.
type GitHubApp struct {
	ID         int64
	PrivateKey *rsa.PrivateKey
}

// Load reads the configuration from the environment variables that getenv
// returns, and reports every missing or invalid one at once.
func Load(getenv func(string) string) (Config, error) {
	cfg := Config{Addr: getenv("EDITY_ADDR")}
	if cfg.Addr == "" {
		cfg.Addr = ":8080"
	}

	var errs []error
	read := func(name string, parse func(string) error) {
		value := getenv(name)
		if value == "" {
			errs = append(errs, fmt.Errorf("%s: not set", name))
		} else if err := parse(value); err != nil {
			errs = append(errs, fmt.Errorf("%s: %w", name, err))
		}
	}
	read("EDITY_SITES_FILE", func(path string) (err error) {
		cfg.Sites, err = readSites(path)
		return err
	})
	read("EDITY_PUBLISHER_GITHUB_APP_ID", func(id string) (err error) {
		cfg.Publisher.ID, err = parseAppID(id)
		return err
	})
	read("EDITY_PUBLISHER_GITHUB_APP_PRIVATE_KEY", func(key string) (err error) {
		cfg.Publisher.PrivateKey, err = parsePrivateKey(key)
		return err
	})
	read("EDITY_ZITADEL_ISSUER", func(issuer string) error {
		cfg.Zitadel.Issuer = issuer
		return checkIssuer(issuer)
	})
	read("EDITY_ZITADEL_CLIENT_ID", func(id string) error {
		cfg.Zitadel.ClientID = id
		return nil
	})
	read("EDITY_ZITADEL_ORGANIZATION_ID", func(id string) error {
		if !digits.MatchString(id) {
			return errors.New("not an organization's ID, which is all digits")
		}
		cfg.Zitadel.OrganizationID = id
		return nil
	})
	read("EDITY_DATABASE_URL", func(address string) (err error) {
		cfg.Database, err = parseDatabase(address)
		return err
	})
	read("EDITY_SESSION_KEY", func(key string) (err error) {
		cfg.SessionKey, err = parseSessionKey(key)
		return err
	})
	read("EDITY_SITE_STATUS_URL", func(address string) error {
		if !isServiceURL(address) {
			return errors.New("not an http or https URL with no credentials, query or fragment")
		}
		cfg.SiteStatus = strings.TrimSuffix(address, "/")
		return nil
	})

	if err := errors.Join(errs...); err != nil {
		return Config{}, err
	}
	return cfg, nil
}

// Issuer returns EDITY_ZITADEL_ISSUER, checked as Load checks it: the same
// setting, so that a command finds the accounts that people log in with.
func Issuer(getenv func(string) string) (string, error) {
	issuer := getenv("EDITY_ZITADEL_ISSUER")
	if issuer == "" {
		return "", errors.New("EDITY_ZITADEL_ISSUER: not set")
	}
	if err := checkIssuer(issuer); err != nil {
		return "", fmt.Errorf("EDITY_ZITADEL_ISSUER: %w", err)
	}
	return issuer, nil
}

// Database returns how to connect to the database of EDITY_DATABASE_URL. It
// doesn't connect. Its error never quotes the URL, which holds a password.
func Database(getenv func(string) string) (*pgxpool.Config, error) {
	address := getenv("EDITY_DATABASE_URL")
	if address == "" {
		return nil, errors.New("EDITY_DATABASE_URL: not set")
	}
	cfg, err := parseDatabase(address)
	if err != nil {
		return nil, fmt.Errorf("EDITY_DATABASE_URL: %w", err)
	}
	return cfg, nil
}

// parseDatabase reads the URL of a PostgreSQL database that the server can
// trust: with its certificate verified, or on the same machine, as in the
// tests.
func parseDatabase(address string) (*pgxpool.Config, error) {
	// Parsed here first, since the error of a URL that isn't one quotes it.
	u, err := url.Parse(address)
	if err != nil || (u.Scheme != "postgres" && u.Scheme != "postgresql") {
		return nil, errors.New("not a postgres:// URL")
	}
	cfg, err := pgxpool.ParseConfig(address)
	if err != nil {
		// What is wrong, without the URL that pgx puts before it.
		if cause := errors.Unwrap(err); cause != nil {
			err = cause
		} else {
			err = errors.New("not a PostgreSQL URL")
		}
		return nil, err
	}
	trusted := func(host string, tls *tls.Config) bool {
		return strings.HasPrefix(host, "/") || site.IsLoopback(host) || tls != nil && !tls.InsecureSkipVerify
	}
	ok := trusted(cfg.ConnConfig.Host, cfg.ConnConfig.TLSConfig)
	for _, other := range cfg.ConnConfig.Fallbacks {
		ok = ok && trusted(other.Host, other.TLSConfig)
	}
	if !ok {
		return nil, errors.New("does not verify the server's certificate, which takes sslmode=verify-full")
	}
	return cfg, nil
}

func readSites(path string) (*site.Registry, error) {
	data, err := os.ReadFile(path) //nolint:gosec // The Developer chooses the path.
	if err != nil {
		return nil, err
	}
	return site.Parse(bytes.NewReader(data))
}

// parseAppID reads a GitHub App ID. Its error never quotes the value, which
// is the private key if the two secrets were swapped.
func parseAppID(text string) (int64, error) {
	id, err := strconv.ParseInt(text, 10, 64)
	if err != nil || id <= 0 {
		return 0, errors.New("not a GitHub App ID")
	}
	return id, nil
}

// digits is what a Zitadel ID is made of.
var digits = regexp.MustCompile(`^[0-9]+$`)

func checkIssuer(issuer string) error {
	if !isIssuer(issuer) {
		return errors.New("not an https URL")
	}
	// OIDC compares the issuer exactly, and Zitadel's has no trailing slash, so
	// every login would fail.
	if strings.HasSuffix(issuer, "/") {
		return errors.New("ends with a slash, which Zitadel's issuer does not")
	}
	return nil
}

// isIssuer tells whether text is the URL of an OIDC issuer the server can
// trust: over https, or over http only on loopback, as in development.
func isIssuer(text string) bool {
	u, err := url.Parse(text)
	if err != nil || u.Host == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" {
		return false
	}
	return u.Scheme == "https" || u.Scheme == "http" && site.IsLoopback(u.Hostname())
}

// isServiceURL tells whether text is the address of a service the server
// calls paths under: http or https, since a service inside the cluster
// answers over plain http, with a host and nothing a path can't follow.
func isServiceURL(text string) bool {
	u, err := url.Parse(text)
	if err != nil || u.Host == "" || u.User != nil || u.RawQuery != "" || u.ForceQuery || u.Fragment != "" {
		return false
	}
	return u.Scheme == "http" || u.Scheme == "https"
}

// parseSessionKey reads the 32 bytes of an AES-256 key in base64. Its error
// never quotes the key.
func parseSessionKey(text string) ([]byte, error) {
	key, err := base64.StdEncoding.DecodeString(text)
	if err != nil || len(key) != 32 {
		return nil, errors.New("not 32 bytes in base64")
	}
	return key, nil
}

// parsePrivateKey reads a PEM RSA key in the PKCS #1 form GitHub hands out,
// or in PKCS #8. Its errors never quote the key.
func parsePrivateKey(text string) (*rsa.PrivateKey, error) {
	block, _ := pem.Decode([]byte(text))
	if block == nil {
		return nil, errors.New("not a PEM private key")
	}
	if key, err := x509.ParsePKCS1PrivateKey(block.Bytes); err == nil {
		return key, nil
	}
	if key, err := x509.ParsePKCS8PrivateKey(block.Bytes); err == nil {
		if key, ok := key.(*rsa.PrivateKey); ok {
			return key, nil
		}
	}
	return nil, errors.New("not an RSA private key")
}
