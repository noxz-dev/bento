package control

import (
	"cmp"
	"context"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"net/netip"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"bento/internal/auth"
	"bento/internal/catalog"
	"bento/internal/config"
	"bento/internal/core"
	"bento/internal/reconciler/plan"
)

// ---- views --------------------------------------------------------------------

// Catalog shows the central catalog together with what main describes in its
// .bento folders, as a new environment would get it.
func (s *Service) Catalog(ctx context.Context, actor core.Identity) (core.CatalogView, error) {
	if err := caller(actor); err != nil {
		return core.CatalogView{}, err
	}
	cat, cfg := s.Central(), s.Config()
	out := core.CatalogView{Components: maps.Clone(cat.Components), Dependencies: cat.Dependencies, Limits: map[string]core.Limit{}, BaseDomain: cfg.BaseDomain}
	filled(&out.Components)
	b, err := s.newest(ctx, "")
	if err == nil {
		var rev core.Revision
		rev, err = s.Resolver.Compose(ctx, core.Environment{Layers: core.Layers{Baseline: b}}, core.Cause{})
		maps.Copy(out.Components, rev.Descriptors)
	}
	if ctx.Err() != nil {
		return core.CatalogView{}, ctx.Err()
	}
	if err != nil {
		s.Log.Warn("read the descriptors of main; the catalog shows the central file only", "error", err)
	}
	for name := range out.Components {
		out.Limits[name] = cfg.Limit(name)
	}
	return out, nil
}

func (s *Service) Capacity(ctx context.Context, actor core.Identity) (core.CapacityView, error) {
	if err := caller(actor); err != nil {
		return core.CapacityView{}, err
	}
	hosts, err := s.Manager.Hosts(ctx)
	if err != nil {
		return core.CapacityView{}, err
	}
	envs, err := s.Store.Environments(ctx, false)
	if err != nil {
		return core.CapacityView{}, err
	}
	cfg := s.Config()
	out := core.CapacityView{Hosts: hosts, Queue: []core.Summary{}, Components: map[string]core.ComponentUse{}, Shared: map[string]core.SharedHealth{}, Balances: cfg.Capacity.Balances()}
	if out.Moves, err = s.Store.RecentEvents(ctx, core.EventFilter{Type: "move", Limit: 20}); err != nil {
		return core.CapacityView{}, err
	}
	for _, e := range queue(envs) {
		sum, _, err := s.summary(ctx, e, actor)
		if err != nil {
			return core.CapacityView{}, err
		}
		out.Queue = append(out.Queue, sum)
	}
	total := map[string]int64{}
	for _, e := range envs {
		if e.Host == "" {
			continue
		}
		p, _ := s.Pool.Observed(e.Host, e.ID)
		for _, c := range p.Containers {
			if c.State != "running" {
				continue
			}
			use := out.Components[c.Service]
			use.Limit = cfg.Limit(c.Service)
			use.Containers++
			use.UsedMax = max(use.UsedMax, c.MemoryBytes)
			total[c.Service] += c.MemoryBytes
			use.UsedAvg = total[c.Service] / int64(use.Containers)
			out.Components[c.Service] = use
		}
	}
	maps.Copy(out.Shared, s.Manager.SharedHealth())
	if s.SharedHealth != nil {
		maps.Copy(out.Shared, s.SharedHealth())
	}
	out.MaxEnvs, _ = strconv.Atoi(cfg.Capacity.Max) // 0 when only memory limits it
	if s.LastSnapshot != nil {
		if at := s.LastSnapshot(); !at.IsZero() {
			out.LastSnapshot = &at
		}
	}
	return out, nil
}

// ---- admin work -----------------------------------------------------------------

func (s *Service) adminWork(actor core.Identity) error {
	if err := admin(actor); err != nil {
		return err
	}
	return s.changing(actor, false)
}

func (s *Service) note(ctx context.Context, actor core.Identity, format string, a ...any) error {
	return s.Store.AppendEvent(ctx, core.Event{Type: "admin", Actor: actor.String(), Message: fmt.Sprintf(format, a...)})
}

func (s *Service) DrainHost(ctx context.Context, actor core.Identity, host core.HostID, drain bool) error {
	if err := s.adminWork(actor); err != nil {
		return err
	}
	if err := s.Manager.SetDraining(ctx, host, drain); err != nil {
		return err
	}
	if drain {
		return s.note(ctx, actor, "Started to drain host %s", host)
	}
	return s.note(ctx, actor, "Host %s takes environments again", host)
}

// RemoveHost forgets a host and its token. One that is connected would come
// back at once, so its runner has to be stopped first.
func (s *Service) RemoveHost(ctx context.Context, actor core.Identity, host core.HostID) error {
	if err := s.adminWork(actor); err != nil {
		return err
	}
	hosts, err := s.Store.Hosts(ctx)
	if err != nil {
		return err
	}
	if !slices.ContainsFunc(hosts, func(h core.Host) bool { return h.ID == host }) {
		return core.Errorf(core.ReasonNotFound, "host %s does not exist", host)
	}
	if _, connected := s.Pool.Runner(host); connected {
		return core.Errorf(core.ReasonConflict, "host %s is connected; drain it and stop its runner first", host)
	}
	tokens, err := s.Store.Tokens(ctx)
	if err != nil {
		return err
	}
	for _, t := range tokens {
		if t.Identity.Kind == core.IdentityRunner && t.Identity.ID == string(host) {
			if err := s.Store.DeleteToken(ctx, t.ID); err != nil && !core.IsReason(err, core.ReasonNotFound) {
				return err
			}
		}
	}
	if err := s.Manager.ForgetHost(ctx, host); err != nil {
		return err
	}
	return s.note(ctx, actor, "Removed host %s", host)
}

var secretRE = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.-]{0,99}$`)

func (s *Service) SetSecret(ctx context.Context, actor core.Identity, name string, req core.SecretRequest) error {
	if err := s.adminWork(actor); err != nil {
		return err
	}
	if !secretRE.MatchString(name) {
		return invalid("the secret name %q may hold letters, digits, dots, hyphens and underscores", name)
	}
	grants := slices.Clone(req.Grants)
	for _, g := range grants {
		if !core.ValidComponentName(g) {
			return invalid("%q is not the name of a component", g)
		}
	}
	slices.Sort(grants)
	grants = slices.Compact(grants)
	to := cmp.Or(strings.Join(grants, ", "), "no component")
	if req.Value != "" {
		if err := s.Deps.Secrets.SetNamed(ctx, name, req.Value, grants, actor.String()); err != nil {
			return err
		}
		if err := s.note(ctx, actor, "Set the secret %s for %s", name, to); err != nil {
			return err
		}
		return s.renewUsers(ctx, actor, name, nil)
	}
	all, err := s.Deps.Secrets.ListNamed(ctx)
	if err != nil {
		return err
	}
	i := slices.IndexFunc(all, func(x core.SecretInfo) bool { return x.Name == name })
	if i < 0 {
		return invalid("the secret %s does not exist yet, so it needs a value", name)
	}
	before := all[i].Grants
	if slices.Equal(before, grants) {
		return nil
	}
	if err := s.Deps.Secrets.GrantNamed(ctx, name, grants, actor.String()); err != nil {
		return err
	}
	if err := s.note(ctx, actor, "Granted the secret %s to %s", name, to); err != nil {
		return err
	}
	return s.renewUsers(ctx, actor, name, func(component string) bool {
		return slices.Contains(before, component) != slices.Contains(grants, component)
	})
}

// Secrets lists the named secrets with what uses them, and the names that
// something uses although they have no value.
func (s *Service) Secrets(ctx context.Context, actor core.Identity) ([]core.SecretInfo, error) {
	if err := admin(actor); err != nil {
		return nil, err
	}
	out, err := s.Deps.Secrets.ListNamed(ctx)
	if err != nil {
		return nil, err
	}
	envs, err := s.Store.Environments(ctx, false)
	if err != nil {
		return nil, err
	}
	type use struct{ components, environments map[string]bool }
	uses := map[string]use{}
	add := func(ds map[string]core.Descriptor, env string) {
		for component, d := range ds {
			for _, name := range namedSecrets(d) {
				u, seen := uses[name]
				if !seen {
					u = use{map[string]bool{}, map[string]bool{}}
					uses[name] = u
				}
				u.components[component] = true
				if env != "" {
					u.environments[env] = true
				}
			}
		}
	}
	add(s.Central().Components, "")
	for _, e := range envs {
		if e.State == core.StateDestroyed {
			continue
		}
		rev, err := s.Store.Revision(ctx, e.ID, e.Revision)
		if err != nil {
			return nil, err
		}
		add(rev.Descriptors, e.Name)
	}
	for name := range uses {
		if !slices.ContainsFunc(out, func(x core.SecretInfo) bool { return x.Name == name }) {
			out = append(out, core.SecretInfo{Name: name, Grants: []string{}, Missing: true})
		}
	}
	for i, x := range out {
		out[i].UsedBy = append([]string{}, slices.Sorted(maps.Keys(uses[x.Name].components))...)
		out[i].Environments = append([]string{}, slices.Sorted(maps.Keys(uses[x.Name].environments))...)
	}
	slices.SortFunc(out, func(a, b core.SecretInfo) int { return cmp.Compare(a.Name, b.Name) })
	return out, nil
}

func (s *Service) DeleteSecret(ctx context.Context, actor core.Identity, name string) error {
	if err := s.adminWork(actor); err != nil {
		return err
	}
	if err := s.Deps.Secrets.DeleteNamed(ctx, name); err != nil {
		return err
	}
	if err := s.note(ctx, actor, "Deleted the secret %s", name); err != nil {
		return err
	}
	return s.renewUsers(ctx, actor, name, nil)
}

func (s *Service) ConfirmSweep(ctx context.Context, actor core.Identity) (core.SweepReport, error) {
	if err := s.adminWork(actor); err != nil {
		return core.SweepReport{}, err
	}
	if s.hygiene == nil {
		return core.SweepReport{}, core.Errorf(core.ReasonNotFound, "this installation does not sweep")
	}
	if err := s.note(ctx, actor, "Confirmed the orphan sweep"); err != nil {
		return core.SweepReport{}, err
	}
	return s.hygiene.ConfirmSweep(ctx, actor)
}

func (s *Service) VerifyBaseline(ctx context.Context, actor core.Identity) error {
	if err := s.adminWork(actor); err != nil {
		return err
	}
	if s.hygiene == nil {
		return core.Errorf(core.ReasonNotFound, "this installation does not check its baseline")
	}
	if err := s.hygiene.RequestBaselineCheck(ctx); err != nil {
		return err
	}
	return s.note(ctx, actor, "Asked for a check of the baseline")
}

// ---- outbound calls -------------------------------------------------------------

func (s *Service) RefusedEgress(_ context.Context, actor core.Identity) ([]core.RefusedCall, error) {
	if err := caller(actor); err != nil {
		return nil, err
	}
	return s.Refused.List(), nil
}

var hostRE = regexp.MustCompile(`^(\*\.)?([a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?\.)*[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?$`)

// AllowEgress adds a destination to what the gates let through, or takes it
// back. The gates of running environments are replaced to learn about it.
func (s *Service) AllowEgress(ctx context.Context, actor core.Identity, req core.EgressRequest) error {
	if err := s.adminWork(actor); err != nil {
		return err
	}
	entry := config.AdminEgress{Component: req.Component, Host: strings.ToLower(strings.TrimSpace(req.Host)), Port: req.Port, Private: req.Private}
	if entry.Component != "*" && !core.ValidComponentName(entry.Component) {
		return invalid("%q is not the name of a component; use * for all", entry.Component)
	}
	if _, err := netip.ParseAddr(entry.Host); err != nil && (len(entry.Host) > 253 || !hostRE.MatchString(entry.Host)) {
		return invalid("%q is not a host name or address", req.Host)
	}
	if entry.Port < 0 || entry.Port > 65535 {
		return invalid("port %d does not exist", entry.Port)
	}
	release, err := hold(ctx, s.egress)
	if err != nil {
		return err
	}
	defer release()
	allowed, err := plan.AllowedEgress(ctx, s.Store)
	if err != nil {
		return err
	}
	// Components whose gates may still have an older list, because a change ended
	// halfway. Whoever changes or repeats anything finishes that as well.
	var behind []string
	raw, ok, err := s.Store.KV(ctx, egressBehindKey)
	if err != nil {
		return err
	}
	if ok && len(raw) > 0 {
		if err := json.Unmarshal(raw, &behind); err != nil {
			return core.Wrap(core.ReasonInternal, err, "read the unfinished change of the outbound calls")
		}
	}
	at := slices.IndexFunc(allowed, func(o config.AdminEgress) bool {
		return o.Component == entry.Component && o.Host == entry.Host && o.Port == entry.Port
	})
	next := slices.Clone(allowed)
	switch {
	case !req.Remove && at < 0:
		next = append(next, entry)
	case !req.Remove:
		next[at] = entry
	case at >= 0:
		next = slices.Delete(next, at, at+1)
	case !slices.Contains(behind, entry.Component):
		return core.Errorf(core.ReasonNotFound, "%s was not allowed for %s through the API", entry.Host, entry.Component)
	}
	if !slices.Equal(next, allowed) {
		if !slices.Contains(behind, entry.Component) {
			behind = append(behind, entry.Component)
		}
		if err := s.setJSON(ctx, egressBehindKey, behind); err != nil {
			return err
		}
		if err := s.setJSON(ctx, plan.EgressKey, next); err != nil {
			return err
		}
		what := "Allowed"
		if req.Remove {
			what = "Stopped allowing"
		}
		where := entry.Host
		if entry.Port != 0 {
			where += ":" + strconv.Itoa(entry.Port)
		}
		if err := s.note(ctx, actor, "%s outbound calls to %s for %s", what, where, entry.Component); err != nil {
			return err
		}
	}
	if len(behind) == 0 {
		return nil
	}
	if err := s.renewGates(ctx, actor, behind); err != nil {
		return err
	}
	return s.Store.SetKV(ctx, egressBehindKey, nil)
}

const egressBehindKey = "egress-behind"

func (s *Service) setJSON(ctx context.Context, key string, v any) error {
	raw, err := json.Marshal(v)
	if err != nil {
		return core.Wrap(core.ReasonInternal, err, "write the record %s", key)
	}
	return s.Store.SetKV(ctx, key, raw)
}

// renewGates replaces the gates of the running environments that have one of
// the components. The others get the present list when they start.
func (s *Service) renewGates(ctx context.Context, actor core.Identity, components []string) error {
	return s.renew(ctx, core.Cause{Actor: actor.String(), Intent: "egress"}, "The allowed outbound calls changed", func(rev core.Revision) []string {
		if slices.ContainsFunc(components, func(name string) bool { _, runs := rev.Components[name]; return runs || name == "*" }) {
			return []string{core.GateService}
		}
		return nil
	})
}

// renewUsers replaces the containers that have the value of a named secret. A
// stopped environment gets the present value when it starts, and a job when it runs.
// which limits it to some components; nil means all of them.
func (s *Service) renewUsers(ctx context.Context, actor core.Identity, secret string, which func(component string) bool) error {
	if s.PokePlatform != nil {
		s.PokePlatform()
	}
	return s.renew(ctx, core.Cause{Actor: actor.String(), Intent: "secret"}, "The secret "+secret+" changed", func(rev core.Revision) []string {
		var out []string
		for _, name := range slices.Sorted(maps.Keys(rev.Descriptors)) {
			if d := rev.Descriptors[name]; d.Kind != core.KindJob && slices.Contains(namedSecrets(d), secret) && (which == nil || which(name)) {
				out = append(out, name)
			}
		}
		return out
	})
}

// namedSecrets are the named secrets that the configuration of a component refers to.
func namedSecrets(d core.Descriptor) []string {
	var found []string
	for _, value := range d.Config {
		// A template that is not valid is reported where it is rendered.
		_, _ = catalog.ExpandTemplate(value, func(key string) (core.Value, error) {
			if name, ok := strings.CutPrefix(key, "secret."); ok && !slices.Contains(found, name) {
				found = append(found, name)
			}
			return core.Value{}, nil
		})
	}
	return found
}

// renew replaces containers of the running environments. It is bento's doing, so
// it counts neither as use of an environment nor against anybody's limits.
func (s *Service) renew(ctx context.Context, cause core.Cause, say string, which func(core.Revision) []string) error {
	envs, err := s.Store.Environments(ctx, false)
	if err != nil {
		return err
	}
	for _, e := range envs {
		if e.Goal != core.GoalRunning {
			continue
		}
		_, _, err = s.change(ctx, e.ID, change{
			actor: core.SystemIdentity, cause: cause, say: say, noPlan: true,
			prepare: func(_ context.Context, e core.Environment, rev core.Revision) (edit, error) {
				names := which(rev)
				if e.Goal != core.GoalRunning {
					names = nil
				}
				return func(now *core.Environment) {
					for _, name := range names {
						bump(now, name)
					}
				}, nil
			},
		})
		if err != nil {
			if now, gone := s.Store.Environment(ctx, e.ID); core.IsReason(gone, core.ReasonNotFound) || gone == nil && !alive(now) {
				continue
			}
			return err
		}
	}
	return nil
}

// ---- tokens ---------------------------------------------------------------------

const (
	agentTTL    = 90 * 24 * time.Hour
	pipelineTTL = 365 * 24 * time.Hour
	maxTokenTTL = 2 * 365 * 24 * time.Hour
	// A new host proves itself once with a join token and then gets its own.
	joinTTL    = time.Hour
	maxJoinTTL = 7 * 24 * time.Hour
	joinToken  = "join"
)

// mcpPrefix and a person's ID make the ID of the agent that acts for that person
// over MCP. Its rights follow the ID, so nobody else may have it.
const mcpPrefix = "mcp-"

var tokenIDRE = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9@._/-]{0,127}$`)

// listed are the purposes that people handle. Sessions, sign-in codes and the
// like are left out.
func listed(t core.Token) bool {
	return slices.Contains([]string{auth.PurposeLogin, string(core.IdentityAgent), string(core.IdentityPipeline), string(core.IdentityRunner), joinToken}, t.Purpose)
}

// ownToken: a person's sign-ins and the agents that person answers for.
func ownToken(t core.Token, id core.Identity) bool {
	return t.Identity.Same(id) || (t.Identity.Kind == core.IdentityAgent && id.Kind == core.IdentityUser && t.Identity.Responsible == id.ID)
}

func (s *Service) Tokens(ctx context.Context, actor core.Identity) ([]core.Token, error) {
	if err := caller(actor); err != nil {
		return nil, err
	}
	if actor.Kind == core.IdentityAgent {
		return nil, core.Errorf(core.ReasonForbidden, "an agent cannot manage tokens")
	}
	all, err := s.Store.Tokens(ctx)
	if err != nil {
		return nil, err
	}
	now := time.Now()
	out := []core.Token{}
	for _, t := range all {
		expired := t.ExpiresAt != nil && !t.ExpiresAt.After(now)
		if !expired && listed(t) && (actor.Admin || ownToken(t, actor)) {
			t.Hash = ""
			out = append(out, t)
		}
	}
	return out, nil
}

// CreateToken issues a credential. It is shown once and stored as a hash.
func (s *Service) CreateToken(ctx context.Context, actor core.Identity, req core.TokenRequest) (core.TokenResponse, error) {
	if err := s.changing(actor, false); err != nil {
		return core.TokenResponse{}, err
	}
	if actor.Kind == core.IdentityAgent {
		return core.TokenResponse{}, core.Errorf(core.ReasonForbidden, "an agent cannot create tokens")
	}
	req.ID = strings.TrimSpace(req.ID)
	if !(req.Kind == core.IdentityRunner && req.ID == "") && !tokenIDRE.MatchString(req.ID) {
		return core.TokenResponse{}, invalid("the ID %q may hold letters, digits and @ . _ / -", req.ID)
	}
	if req.Platform && req.Kind != core.IdentityRunner {
		return core.TokenResponse{}, invalid("only a runner can be the platform host")
	}
	if req.Platform && req.ID == "" {
		return core.TokenResponse{}, invalid("name the platform host")
	}
	t := core.Token{Identity: core.Identity{Kind: req.Kind, ID: req.ID}, Purpose: string(req.Kind), CreatedAt: time.Now()}
	ttl, longest := agentTTL, maxTokenTTL
	switch req.Kind {
	case core.IdentityAgent:
		t.Identity.Responsible = strings.ToLower(strings.TrimSpace(req.Responsible))
		if t.Identity.Responsible == "" && actor.Kind == core.IdentityUser {
			t.Identity.Responsible = actor.ID
		}
		if t.Identity.Responsible == "" {
			return core.TokenResponse{}, invalid("name the person who is responsible for the agent")
		}
		if !actor.Admin && t.Identity.Responsible != actor.ID {
			return core.TokenResponse{}, core.Errorf(core.ReasonForbidden, "only an admin can make somebody else responsible for an agent")
		}
		if person, ok := strings.CutPrefix(req.ID, mcpPrefix); ok && person != strings.ToLower(t.Identity.Responsible) {
			return core.TokenResponse{}, core.Errorf(core.ReasonForbidden, "the ID %s is for the MCP client of %s; choose another ID", req.ID, person)
		}
		other, err := s.responsible(ctx, req.ID)
		if err != nil && !core.IsReason(err, core.ReasonNotFound) {
			return core.TokenResponse{}, err
		}
		if err == nil && other != t.Identity.Responsible {
			// The rights of an agent follow its ID, so a second person must not get it.
			return core.TokenResponse{}, core.Errorf(core.ReasonConflict, "the agent %s belongs to somebody else; choose another ID", req.ID)
		}
	case core.IdentityPipeline:
		ttl = pipelineTTL
		if err := admin(actor); err != nil {
			return core.TokenResponse{}, err
		}
	case core.IdentityRunner:
		t.Purpose, t.OneTime, ttl, longest = joinToken, true, joinTTL, maxJoinTTL
		if err := admin(actor); err != nil {
			return core.TokenResponse{}, err
		}
		t.Platform = req.Platform
	default:
		return core.TokenResponse{}, invalid("the kind is %q; use agent, pipeline or runner", req.Kind)
	}
	if req.TTL < 0 || req.TTL.D() > longest {
		return core.TokenResponse{}, invalid("the token can be valid for at most %s", short(longest))
	}
	if req.TTL > 0 {
		ttl = req.TTL.D()
	}
	end := t.CreatedAt.Add(ttl)
	t.ExpiresAt = &end
	secret, err := auth.NewSecret(s.Rand)
	if err != nil {
		return core.TokenResponse{}, err
	}
	var id [8]byte
	if _, err := io.ReadFull(s.Rand, id[:]); err != nil {
		return core.TokenResponse{}, core.Wrap(core.ReasonInternal, err, "draw an identifier")
	}
	t.ID, t.Hash = hex.EncodeToString(id[:]), auth.HashToken(secret)
	if err := s.Store.SaveToken(ctx, t); err != nil {
		return core.TokenResponse{}, err
	}
	if err := s.note(ctx, actor, "Created a %s token for %s", t.Purpose, cmp.Or(req.ID, "a new host")); err != nil {
		return core.TokenResponse{}, err
	}
	t.Hash = ""
	return core.TokenResponse{Token: secret, Info: t}, nil
}

// responsible finds the person behind an agent, from its tokens and from the
// environments it created.
func (s *Service) responsible(ctx context.Context, agent string) (string, error) {
	tokens, err := s.Store.Tokens(ctx)
	if err != nil {
		return "", err
	}
	id := core.Identity{Kind: core.IdentityAgent, ID: agent}
	person, mcp := strings.CutPrefix(agent, mcpPrefix)
	now := time.Now()
	for _, t := range tokens {
		if mcp && strings.ToLower(t.Identity.Responsible) != person {
			continue // from before the rule about these IDs
		}
		if t.Identity.Same(id) && (t.ExpiresAt == nil || t.ExpiresAt.After(now)) {
			return t.Identity.Responsible, nil
		}
	}
	envs, err := s.Store.Environments(ctx, false)
	if err != nil {
		return "", err
	}
	for _, e := range envs {
		if o := e.Creator; o.Same(id) && !(mcp && strings.ToLower(o.Responsible) != person) {
			return o.Responsible, nil
		}
	}
	return "", core.Errorf(core.ReasonNotFound, "there is no agent %s", agent)
}

func (s *Service) DeleteToken(ctx context.Context, actor core.Identity, id string) error {
	if err := s.changing(actor, false); err != nil {
		return err
	}
	all, err := s.Store.Tokens(ctx)
	if err != nil {
		return err
	}
	i := slices.IndexFunc(all, func(t core.Token) bool { return t.ID == id && listed(t) })
	if i < 0 || actor.Kind == core.IdentityAgent || (!actor.Admin && !ownToken(all[i], actor)) {
		return core.Errorf(core.ReasonNotFound, "you have no token %s", id)
	}
	if err := s.Store.DeleteToken(ctx, id); err != nil {
		return err
	}
	return s.note(ctx, actor, "Deleted a %s token of %s", all[i].Purpose, all[i].Identity.ID)
}
