package access

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"uuid"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
)

// Setup is everything a new Organization starts with.
type Setup struct {
	// Developer makes the change. Their Person is created first if they have
	// none.
	Developer Account
	// Administrator is the Organization's first, who can be the Developer.
	// Their Person is created if they have none.
	Administrator Account
	// Organization is its name.
	Organization string
	// Site is its Site's address name.
	Site string
	// Permissions are what the Administrator may do. An Administrator without
	// any manages people and can't open the Site.
	Permissions []Action
	// AllSites gives them on every Site of the Organization, the ones to come
	// included, and not only on this one.
	AllSites bool
	// Reason is why, for the history.
	Reason string
}

// SetupResult identifies what a Setup created, or found, for the two Persons.
type SetupResult struct {
	DeveloperID     uuid.UUID `json:"developer"`
	AdministratorID uuid.UUID `json:"administrator"`
	OrganizationID  uuid.UUID `json:"organization"`
	MemberID        uuid.UUID `json:"member"`
	SiteID          uuid.UUID `json:"site"`
	// GrantID is nil when the Administrator got no Permissions.
	GrantID *uuid.UUID `json:"grant"`
}

// ErrNameTaken is an address name that a Site has, or had before a rename.
var ErrNameTaken = errors.New("another Site has this address name, or had it")

// slugFormat is a DNS label. A name is kept for good, even a mistyped one.
var slugFormat = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?$`)

func (s Setup) check() error {
	var errs []error
	if err := checkReason(s.Reason); err != nil {
		errs = append(errs, err)
	}
	for _, person := range []struct {
		who     string
		account Account
	}{{"Developer", s.Developer}, {"Administrator", s.Administrator}} {
		if person.account.Issuer == "" || person.account.Subject == "" {
			errs = append(errs, fmt.Errorf("the %s's account needs an issuer and a subject", person.who))
		}
		// Nobody could sign in as this Person, and the Site's name would be
		// used up.
		if strings.Contains(person.account.Subject, "@") {
			errs = append(errs, fmt.Errorf("the %s's subject is an address, not the account's ID", person.who))
		}
	}
	if strings.TrimSpace(s.Organization) == "" {
		errs = append(errs, errors.New("the Organization needs a name"))
	}
	if !slugFormat.MatchString(s.Site) {
		errs = append(errs, fmt.Errorf("the Site's address name %q is not lowercase letters, digits and hyphens", s.Site))
	}
	for _, p := range s.Permissions {
		if !p.known() {
			errs = append(errs, fmt.Errorf("%q is not a Permission", p))
		}
	}
	return errors.Join(errs...)
}

// SetUp creates an Organization with its first Administrator, its Site and
// their Grant, all of it or nothing. Run again it is refused, because the
// Site's address name is taken.
func (a *Access) SetUp(ctx context.Context, s Setup) (SetupResult, error) {
	if err := s.check(); err != nil {
		return SetupResult{}, err
	}
	var made SetupResult
	err := a.change(ctx, func(tx pgx.Tx) (err error) {
		made, err = s.run(ctx, tx)
		return err
	})
	var refused *pgconn.PgError
	if errors.As(err, &refused) && (refused.ConstraintName == "site_slug_key" || refused.ConstraintName == "site_slug_pkey") {
		err = ErrNameTaken
	}
	if errors.Is(err, ErrUnknownOutcome) {
		return SetupResult{}, err
	}
	if err != nil {
		return SetupResult{}, fmt.Errorf("nothing was set up: %w", err)
	}
	return made, nil
}

func (s Setup) run(ctx context.Context, tx pgx.Tx) (made SetupResult, err error) {
	record := func(e event) error {
		e.actor, e.reason = made.DeveloperID, s.Reason
		return recordDeveloper(ctx, tx, e)
	}
	// person sets id to the account's Person, who is created if there is none.
	person := func(id *uuid.UUID, who string, account Account) error {
		found, active, err := findPerson(ctx, tx, account.Issuer, account.Subject)
		if err == nil && !active {
			return fmt.Errorf("the %s's Person is disabled or erased", who)
		}
		if !errors.Is(err, ErrNoPerson) {
			*id = found
			return err
		}
		if strings.TrimSpace(account.Name) == "" || strings.Contains(account.Name, "@") {
			return fmt.Errorf("the %s is new to Edity and needs a name, which can't be an address", who)
		}
		if *id, err = createPerson(ctx, tx, account); err != nil {
			return err
		}
		return record(event{action: personCreated, affected: id})
	}

	if err := person(&made.DeveloperID, "Developer", s.Developer); err != nil {
		return made, err
	}
	if err := person(&made.AdministratorID, "Administrator", s.Administrator); err != nil {
		return made, err
	}

	made.OrganizationID = uuid.New()
	if _, err := tx.Exec(ctx, "INSERT INTO organization(id, name) VALUES ($1, $2)", made.OrganizationID, s.Organization); err != nil {
		return made, err
	}
	if err := record(event{action: organizationCreated, organization: &made.OrganizationID}); err != nil {
		return made, err
	}

	made.MemberID = uuid.New()
	if _, err := tx.Exec(ctx, "INSERT INTO member(organization_id, id, actor_id, role) VALUES ($1, $2, $3, 'administrator')",
		made.OrganizationID, made.MemberID, made.AdministratorID); err != nil {
		return made, err
	}
	if err := record(event{
		action: memberAdded, organization: &made.OrganizationID, affected: &made.AdministratorID, object: &made.MemberID,
		after: map[string]any{"role": "administrator"},
	}); err != nil {
		return made, err
	}

	if made.SiteID, err = createSite(ctx, tx, made.OrganizationID, s.Site); err != nil {
		return made, err
	}
	if err := record(event{action: siteCreated, organization: &made.OrganizationID, site: &made.SiteID}); err != nil {
		return made, err
	}

	if len(s.Permissions) == 0 {
		return made, nil
	}
	g := grant{organization: made.OrganizationID, member: made.MemberID, givenBy: made.DeveloperID, permissions: s.Permissions}
	if !s.AllSites {
		g.site = &made.SiteID
	}
	id, err := g.give(ctx, tx)
	if err != nil {
		return made, err
	}
	made.GrantID = &id
	return made, record(event{
		action: grantGiven, organization: &made.OrganizationID, affected: &made.AdministratorID, site: g.site, object: &id,
		after: map[string]any{"permissions": g.permissions, "all_sites": s.AllSites, "ends_at": nil},
	})
}

// createSite adds a Site that owner owns. Everyone with a Grant on all of
// owner's Sites has access to it at once.
func createSite(ctx context.Context, tx pgx.Tx, owner uuid.UUID, slug string) (uuid.UUID, error) {
	id := uuid.New()
	if _, err := tx.Exec(ctx, "INSERT INTO site(id, slug, owner_id) VALUES ($1, $2, $3)", id, slug, owner); err != nil {
		return id, err
	}
	if _, err := tx.Exec(ctx, "INSERT INTO site_slug(slug, site_id) VALUES ($1, $2)", slug, id); err != nil {
		return id, err
	}
	_, err := tx.Exec(ctx, "INSERT INTO site_organization(organization_id, site_id, role) VALUES ($1, $2, 'owner')", owner, id)
	return id, err
}

// grant is Permissions given together to a Member.
type grant struct {
	organization, member uuid.UUID
	// site is the Site they are for, or nil for all of the Organization's.
	site        *uuid.UUID
	givenBy     uuid.UUID
	permissions []Action
}

func (g *grant) give(ctx context.Context, tx pgx.Tx) (uuid.UUID, error) {
	g.permissions = slices.Compact(slices.Sorted(slices.Values(g.permissions)))
	id := uuid.New()
	var err error
	permissions := "INSERT INTO grant_permission(grant_id, permission) SELECT $1, unnest($2::text[])"
	if g.site != nil {
		_, err = tx.Exec(ctx, "INSERT INTO site_access(id, organization_id, site_id, member_id, given_by) VALUES ($1, $2, $3, $4, $5)",
			id, g.organization, *g.site, g.member, g.givenBy)
	} else {
		permissions = "INSERT INTO organization_grant_permission(grant_id, permission) SELECT $1, unnest($2::text[])"
		_, err = tx.Exec(ctx, "INSERT INTO organization_access(id, organization_id, member_id, given_by) VALUES ($1, $2, $3, $4)",
			id, g.organization, g.member, g.givenBy)
	}
	if err != nil {
		return id, err
	}
	_, err = tx.Exec(ctx, permissions, id, g.permissions)
	return id, err
}
