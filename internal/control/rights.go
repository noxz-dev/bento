package control

import (
	"context"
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

// changing is the check of every operation that writes. A dry run reads only.
func (s *Service) changing(id core.Identity, dryRun bool) error {
	if err := caller(id); err != nil {
		return err
	}
	perMinute := s.Config().Quota(id.Kind).ChangesPerMinute
	if dryRun || id.Kind == core.IdentitySystem || perMinute <= 0 {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	l := s.limits[id.String()]
	if l == nil {
		if len(s.limits) >= maxLimiters {
			for key, l := range s.limits {
				if l.Tokens() >= float64(l.Burst()) {
					delete(s.limits, key)
				}
			}
		}
		l = rate.NewLimiter(0, perMinute)
		s.limits[id.String()] = l
	}
	l.SetLimit(rate.Every(time.Minute / time.Duration(perMinute)))
	l.SetBurst(perMinute)
	if !l.Allow() {
		return core.Errorf(core.ReasonRateLimited, "you made more than %d changes in a minute", perMinute)
	}
	return nil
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

var rank = map[core.Role]int{core.RoleReader: 0, core.RoleMember: 1, core.RoleOwner: 2}

// need checks the role of the caller in an environment.
func need(e core.Environment, id core.Identity, role core.Role) error {
	if rank[e.RoleOf(id)] >= rank[role] {
		return nil
	}
	who := "its owners"
	if role == core.RoleMember {
		who = "its owners and members"
	}
	return core.Errorf(core.ReasonForbidden, "%s belongs to %s; only %s can do this", e.Name, ownerName(e), who)
}

func ownerName(e core.Environment) string {
	if len(e.Owners) == 0 {
		return "nobody"
	}
	if o := e.Owners[0]; o.Name != "" {
		return o.Name
	}
	return e.Owners[0].ID
}

// mayOverride: a member changes what nobody else decided about.
func mayOverride(e core.Environment, rev core.Revision, id core.Identity, component string) error {
	if e.RoleOf(id) == core.RoleOwner {
		return nil
	}
	if o, ok := e.Layers.Overrides[component]; ok {
		if o.Source == id.String() {
			return nil
		}
		if strings.HasPrefix(o.Source, "pr:") {
			return core.Errorf(core.ReasonForbidden, "a rollback holds %s at commit %s; only an owner of %s can change that", component, o.Commit.Short(), e.Name)
		}
		return core.Errorf(core.ReasonForbidden, "%s follows a branch that %s chose; only an owner of %s can change that", component, o.Source, e.Name)
	}
	key, fromPR := strings.CutPrefix(rev.Components[component].Source, "pr:")
	if m, ok := e.Layers.Members[key]; fromPR && ok && !m.Author.Same(id) {
		return core.Errorf(core.ReasonForbidden, "%s comes from pull request %s of %s; only an owner of %s can change that", component, key, m.Author.ID, e.Name)
	}
	return nil
}

// ---- quota ------------------------------------------------------------------

// room checks that somebody may own one more environment. Call it with naming held.
func (s *Service) room(ctx context.Context, owner core.Identity) error {
	limit := s.Config().Quota(owner.Kind).Environments
	if owner.Kind == core.IdentitySystem || limit <= 0 {
		return nil
	}
	envs, err := s.Store.Environments(ctx, false)
	if err != nil {
		return err
	}
	var owned []string
	for _, e := range envs {
		if alive(e) && e.Name != core.MainEnvName && len(e.Owners) > 0 && e.Owners[0].Same(owner) {
			owned = append(owned, e.Name)
		}
	}
	if len(owned) < limit {
		return nil
	}
	slices.Sort(owned)
	return core.Errorf(core.ReasonQuotaExceeded, "%s owns %d of %d environments: %s", owner.ID, len(owned), limit, strings.Join(owned, ", "))
}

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
func defaults(cfg *config.Config, owner core.Identity) core.Policy {
	p := core.Policy{AutoUpdate: true, IdleStopAfter: cfg.Quota(owner.Kind).IdleStop, OnSchemaConflict: "ask", SeedSet: "none"}
	if owner.Kind == core.IdentityAgent {
		p.OnSchemaConflict = "reset"
	}
	return p
}

// patched applies a policy patch. Only an admin may let an environment idle
// longer than the quota of its owner says.
func (s *Service) patched(p core.Policy, patch *core.PolicyPatch, owner, actor core.Identity) (core.Policy, error) {
	if patch == nil {
		return p, nil
	}
	if patch.AutoUpdate != nil {
		p.AutoUpdate = *patch.AutoUpdate
	}
	if patch.IdleStopAfter != nil {
		idle, limit := patch.IdleStopAfter.D(), s.Config().Quota(owner.Kind).IdleStop.D()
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
