package access

import (
	"context"
	"uuid"

	"github.com/RMYPG/edity-server/internal/fields"
)

// Decisions are what an Actor may do on one Site, from a single reading of the
// database, so that they agree with each other.
type Decisions struct {
	View Decision
	Edit Decision
	// Publish is for the Changes of someone who edits, so it takes the
	// Permission to edit as well, through the same Organization.
	Publish Decision
}

// Allowed lists the Actions the Actor may do, viewing first and publishing
// last.
func (d Decisions) Allowed() []Action {
	allowed := []Action{}
	for _, one := range []struct {
		action   Action
		decision Decision
	}{{View, d.View}, {Edit, d.Edit}, {Publish, d.Publish}} {
		if one.decision.Allowed {
			allowed = append(allowed, one.action)
		}
	}
	return allowed
}

// CheckAll is Check for everything actor may do on site at once. An error means
// what it means for Check.
func (a *Access) CheckAll(ctx context.Context, actor Actor, site uuid.UUID) (Decisions, error) {
	if actor.CredentialID != nil {
		no := Decision{Reason: NoAccess}
		return Decisions{View: no, Edit: no, Publish: no}, nil
	}
	paths, err := a.paths(ctx, actor, &site)
	if err != nil {
		return Decisions{}, err
	}
	on := func(action Action, target Target) Decision {
		_, permissions, understood := needs(action, target)
		return decide(paths, action, permissions, understood)
	}
	return Decisions{
		View:    on(View, Site{ID: site}),
		Edit:    on(Edit, Site{ID: site}),
		Publish: on(Publish, Changes{Site: site, Kinds: []fields.Kind{fields.Field}}),
	}, nil
}
