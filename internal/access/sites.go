package access

import (
	"context"
	"errors"
	"fmt"
	"time"
	"uuid"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
)

// Pausable is what to pause or resume: a Site, by address name, or an
// Organization.
type Pausable struct {
	Site         string
	Organization uuid.UUID
}

func (p Pausable) check() error {
	if (p.Site != "") == (p.Organization != uuid.Nil()) {
		return errors.New("say either which Site or which Organization")
	}
	return nil
}

// Pause stops editing and publishing: everyone's on a Site, or that of an
// Organization's people and everyone's on the Sites it owns. Viewing goes on,
// and every Grant stays.
func (a *Access) Pause(ctx context.Context, o Order, p Pausable) (Done, error) {
	return a.setPause(ctx, o, p, true)
}

// Resume ends a pause, and leaves access as it was before it, but for what was
// changed or ended meanwhile.
func (a *Access) Resume(ctx context.Context, o Order, p Pausable) (Done, error) {
	return a.setPause(ctx, o, p, false)
}

func (a *Access) setPause(ctx context.Context, o Order, p Pausable, pause bool) (Done, error) {
	return a.carryOut(ctx, o, p.check(), func(w *work) error {
		var site *uuid.UUID
		organization, action := p.Organization, organizationResumed
		if pause {
			action = organizationPaused
		}
		read, write := "SELECT id, paused_at FROM organization WHERE id = $1",
			"UPDATE organization SET paused_at = CASE WHEN $2 THEN clock_timestamp() END WHERE id = $1 RETURNING paused_at"
		id := organization
		if p.Site != "" {
			found, err := findSite(ctx, w.tx, p.Site)
			if err != nil {
				return err
			}
			action = siteResumed
			if pause {
				action = sitePaused
			}
			site, id = &found, found
			read, write = "SELECT owner_id, paused_at FROM site WHERE id = $1",
				"UPDATE site SET paused_at = CASE WHEN $2 THEN clock_timestamp() END WHERE id = $1 RETURNING paused_at"
		}
		var before, after *time.Time
		if err := w.tx.QueryRow(ctx, read, id).Scan(&organization, &before); errors.Is(err, pgx.ErrNoRows) {
			return ErrNoOrganization
		} else if err != nil {
			return err
		}
		// Pausing again would lose when it began.
		if pause && before != nil {
			return fmt.Errorf("it is paused already, since %s", before.Format(time.RFC3339))
		}
		if !pause && before == nil {
			return errors.New("it is not paused")
		}
		if err := w.tx.QueryRow(ctx, write, id, pause).Scan(&after); err != nil {
			return err
		}
		return w.record(ctx, event{
			action: action, organization: &organization, site: site,
			before: map[string]any{"paused_at": before}, after: map[string]any{"paused_at": after},
		})
	})
}

// PauseAll pauses every Organization that isn't, and so every Site. It is for a
// database that was just restored, where access removed since the backup is
// back. The answer lists the ones it paused, so not those that were paused for
// a reason of their own. With nothing left to pause it changes nothing.
func (a *Access) PauseAll(ctx context.Context, o Order) (Done, error) {
	return a.carryOut(ctx, o, nil, func(w *work) error {
		rows, _ := w.tx.Query(ctx, `WITH paused AS (
				UPDATE organization SET paused_at = clock_timestamp() WHERE paused_at IS NULL RETURNING id, paused_at
			) SELECT id, paused_at FROM paused ORDER BY id`)
		type organization struct {
			ID       uuid.UUID
			PausedAt time.Time
		}
		paused, err := pgx.CollectRows(rows, pgx.RowToStructByPos[organization])
		if err != nil {
			return err
		}
		for _, p := range paused {
			if err := w.record(ctx, event{
				action: organizationPaused, organization: &p.ID,
				before: map[string]any{"paused_at": nil}, after: map[string]any{"paused_at": p.PausedAt},
			}); err != nil {
				return err
			}
		}
		return nil
	})
}

// Rename gives a Site another address name. Access doesn't depend on the name,
// and the Site is still found by the ones it had, which no other can take. It
// can take one of its own back.
func (a *Access) Rename(ctx context.Context, o Order, site, name string) (Done, error) {
	var invalid error
	if !slugFormat.MatchString(name) {
		invalid = fmt.Errorf("the new address name %q is not lowercase letters, digits and hyphens", name)
	}
	done, err := a.carryOut(ctx, o, invalid, func(w *work) error {
		id, err := findSite(ctx, w.tx, site)
		if err != nil {
			return err
		}
		var before string
		var owner uuid.UUID
		if err := w.tx.QueryRow(ctx, "SELECT slug, owner_id FROM site WHERE id = $1", id).Scan(&before, &owner); err != nil {
			return err
		}
		if before == name {
			return errors.New("the Site has this address name already")
		}
		// The name can be this Site's from before. If it is another's, the
		// database refuses: here if that one has it now, and at COMMIT if it had.
		if _, err := w.tx.Exec(ctx, "INSERT INTO site_slug(slug, site_id) VALUES ($1, $2) ON CONFLICT DO NOTHING", name, id); err != nil {
			return err
		}
		if _, err := w.tx.Exec(ctx, "UPDATE site SET slug = $2 WHERE id = $1", id, name); err != nil {
			return err
		}
		return w.record(ctx, event{
			action: siteRenamed, organization: &owner, site: &id,
			before: map[string]any{"slug": before}, after: map[string]any{"slug": name},
		})
	})
	var refused *pgconn.PgError
	if errors.As(err, &refused) && (refused.ConstraintName == "site_slug_key" || refused.ConstraintName == "site_slug_id_fkey") {
		err = fmt.Errorf("nothing was changed: %w", ErrNameTaken)
	}
	return done, err
}
