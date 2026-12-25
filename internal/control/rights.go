package control

import (
	"cmp"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"time"

	"golang.org/x/time/rate"

	"bento/internal/config"
	"bento/internal/core"
)

// caller refuses identities that have no business with environments. Pipelines
// and runners have endpoints of their own.
func caller(id core.Identity) error {
	switch id.Kind {
	case core.IdentityUser, core.IdentityAgent, core.IdentitySystem:
		if id.ID != "" {
			return nil
		}
	case "":
		return core.Errorf(core.ReasonUnauthorized, "nobody is signed in")
	}
	return core.Errorf(core.ReasonForbidden, "a %s cannot use this operation", id.Kind)
}

// maxLimiters bounds the memory of the rate limits.
const maxLimiters = 1000

// previewsPerChange: a dry run writes nothing, but it asks the Git host and the
// registry. Its limit is apart, so looking at plans never uses up the changes.
const previewsPerChange = 4

// changing is the check of every operation that writes.
func (s *Service) changing(id core.Identity, dryRun bool) error {
	if dryRun {
		return s.Preview(id)
	}
	return s.throttle(id, "", 1, "changes")
}

// Preview is the check of every operation that changes nothing and makes bento
// ask other systems.
func (s *Service) Preview(id core.Identity) error {
	return s.throttle(id, "preview ", previewsPerChange, "dry runs")
}

// throttle counts a call for the caller. An agent's call counts for all agents of
// its person as well, because a person can make any number of them.
func (s *Service) throttle(id core.Identity, budget string, times int, what string) error {
	if err := caller(id); err != nil {
		return err
	}
	if id.Kind == core.IdentitySystem {
		return nil
	}
	cfg := s.Config()
	s.mu.Lock()
	defer s.mu.Unlock()
	if limit := cfg.Quota(id.Kind).ChangesPerMinute * times; !s.allow(budget+id.String(), limit) {
		return core.Errorf(core.ReasonRateLimited, "you made more than %d %s in a minute", limit, what)
	}
	if id.Kind != core.IdentityAgent || id.Responsible == "" {
		return nil
	}
	if limit := cfg.Quotas.People.ChangesPerMinute * times; !s.allow(budget+"agents of "+strings.ToLower(id.Responsible), limit) {
		return core.Errorf(core.ReasonRateLimited, "the agents of %s together made more than %d %s in a minute", id.Responsible, limit, what)
	}
	return nil
}

// allow takes one from a limit. Call it with mu held.
func (s *Service) allow(key string, perMinute int) bool {
	if perMinute <= 0 {
		return true
	}
	l := s.limits[key]
	if l == nil {
		if len(s.limits) >= maxLimiters {
			for key, l := range s.limits {
				if l.Tokens() >= float64(l.Burst()) {
					delete(s.limits, key)
				}
			}
		}
		l = rate.NewLimiter(0, perMinute)
		s.limits[key] = l
	}
	l.SetLimit(rate.Every(time.Minute / time.Duration(perMinute)))
	l.SetBurst(perMinute)
	return l.Allow()
}

// admin is a person with the admin role, or bento itself. An agent never is one.
func admin(id core.Identity) error {
	if err := caller(id); err != nil {
		return err
	}
	if id.Kind == core.IdentityAgent || !id.Admin {
		return core.Errorf(core.ReasonForbidden, "only an admin can do this")
	}
	return nil
}

// seedRE: the name reaches the seed job as a variable.
var seedRE = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]{0,40}$`)

// need refuses who may only read the environment.
func need(e core.Environment, id core.Identity) error {
	switch {
	case e.RoleOf(id) == core.RoleEditor:
		return nil
	case id.Kind == core.IdentityAgent:
		return core.Errorf(core.ReasonForbidden, "%s was created by %s; an agent changes only environments it created", e.Name, creatorName(e))
	}
	return core.Errorf(core.ReasonForbidden, "%s belongs to bento; only an admin can change it", e.Name)
}

func creatorName(e core.Environment) string {
	return cmp.Or(e.Creator.Name, e.Creator.ID, "nobody")
}

// others are the people besides the caller whose work is in the environment.
func others(e core.Environment, actor core.Identity) []core.Identity {
	return slices.DeleteFunc(e.People(), actor.Same)
}

// hits names the others in a question for a confirmation.
func hits(e core.Environment, actor core.Identity) string {
	var names []string
	for _, id := range others(e, actor) {
		names = append(names, cmp.Or(id.Name, id.ID))
	}
	if len(names) == 0 {
		return ""
	}
	return ". It also has work of " + strings.Join(names, ", ")
}

// ---- limits -----------------------------------------------------------------

// lifetime checks a wanted lifetime. Zero means the default.
func lifetime(q config.Quota, wanted time.Duration) (time.Duration, error) {
	if wanted < 0 {
		return 0, invalid("the lifetime must be positive")
	}
	if wanted == 0 {
		return q.Lifetime.D(), nil
	}
	if limit := q.MaxLifetime.D(); wanted > limit {
		return 0, core.Errorf(core.ReasonQuotaExceeded, "a lifetime of %s is over the limit of %s", short(wanted), short(limit))
	}
	return wanted, nil
}

// short writes 72h0m0s as 72h.
func short(d time.Duration) string {
	if d >= time.Hour && d%time.Hour == 0 {
		return fmt.Sprintf("%dh", d/time.Hour)
	}
	return d.String()
}

// defaults is the policy of a new environment.
func defaults(cfg *config.Config, creator core.Identity) core.Policy {
	p := core.Policy{AutoUpdate: true, IdleStopAfter: cfg.Quota(creator.Kind).IdleStop, OnSchemaConflict: "ask", SeedSet: "none"}
	if creator.Kind == core.IdentityAgent {
		p.OnSchemaConflict = "reset"
	}
	return p
}

// patched applies a policy patch. Only an admin may let an environment idle
// longer than the limit for its creator says.
func (s *Service) patched(p core.Policy, patch *core.PolicyPatch, creator, actor core.Identity) (core.Policy, error) {
	if patch == nil {
		return p, nil
	}
	if patch.AutoUpdate != nil {
		p.AutoUpdate = *patch.AutoUpdate
	}
	if patch.IdleStopAfter != nil {
		idle, limit := patch.IdleStopAfter.D(), s.Config().Quota(creator.Kind).IdleStop.D()
		switch {
		case idle < 0 || (idle > 0 && idle < time.Minute):
			return p, invalid("idle_stop_after must be at least a minute, or 0 for never")
		case (idle == 0 || idle > limit) && limit > 0 && !actor.Admin:
			return p, core.Errorf(core.ReasonQuotaExceeded, "idle_stop_after can be at most %s", short(limit))
		}
		p.IdleStopAfter = core.Duration(idle)
	}
	if patch.OnSchemaConflict != nil {
		if v := *patch.OnSchemaConflict; v != "ask" && v != "reset" {
			return p, invalid("on_schema_conflict is %q; use ask or reset", v)
		}
		p.OnSchemaConflict = *patch.OnSchemaConflict
	}
	if patch.SeedSet != nil {
		if !seedRE.MatchString(*patch.SeedSet) {
			return p, invalid("seed is %q; use the name of a seed set, or none", *patch.SeedSet)
		}
		p.SeedSet = *patch.SeedSet
	}
	return p, nil
}
