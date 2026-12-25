package cli

import (
	"context"
	"fmt"
	"io"
	"maps"
	"net"
	"slices"
	"strconv"
	"strings"
	"time"

	"bento/internal/core"
)

func (c *call) catalog() error {
	_, cl, err := c.begin(0, 0)
	if err != nil {
		return err
	}
	cat, err := cl.Catalog(c.ctx, nobody)
	if err != nil {
		return err
	}
	if c.json {
		c.printJSON(cat)
		return nil
	}
	var rows [][]string
	for _, name := range slices.Sorted(maps.Keys(cat.Components)) {
		d := cat.Components[name]
		kind := string(d.Kind)
		if d.Stage != "" {
			kind += " (" + string(d.Stage) + ")"
		}
		if d.Scope == core.ScopeShared {
			kind = "shared service"
		}
		l := cat.Limits[name]
		rows = append(rows, []string{name, kind, orDash(string(d.Repository)), orDash(strings.Join(slices.Sorted(maps.Keys(d.Needs.Dependencies)), ", ")), size(l.Reserve) + " / " + size(l.Memory)})
	}
	if cat.Incomplete != "" {
		c.warn("components described in .bento folders are missing, because main cannot be read: %s", cat.Incomplete)
	}
	c.table([]string{"COMPONENT", "KIND", "REPOSITORY", "NEEDS", "MEMORY (RESERVED / LIMIT)"}, rows)
	c.say("")
	rows = nil
	for _, name := range slices.Sorted(maps.Keys(cat.Dependencies)) {
		d := cat.Dependencies[name]
		var modes []string
		for _, m := range d.Modes {
			modes = append(modes, string(m))
		}
		rows = append(rows, []string{name, string(d.Engine), d.Image, strings.Join(modes, ", ")})
	}
	c.table([]string{"DEPENDENCY", "ENGINE", "IMAGE", "MODES"}, rows)
	return nil
}

func (c *call) hostList() error {
	_, cl, err := c.begin(0, 0)
	if err != nil {
		return err
	}
	view, err := cl.Capacity(c.ctx, nobody)
	if err != nil {
		return err
	}
	if c.json {
		c.printJSON(view)
		return nil
	}
	var rows [][]string
	for _, h := range view.Hosts {
		state := "connected"
		if !h.Connected {
			state = "last seen " + since(h.LastHeartbeat)
		}
		if h.Draining {
			state += ", draining"
		}
		if h.HotSince != nil {
			state += ", short of memory or CPU"
		}
		cpu := "-"
		if h.CPUs > 0 {
			cpu = fmt.Sprintf("%.0f%% of %d", h.CPUUsed*100, h.CPUs)
		}
		rows = append(rows, []string{string(h.ID), state, size(h.Reserved) + " of " + size(h.Capacity), size(h.MemoryUsed) + " of " + size(h.MemoryTotal), cpu, size(h.DiskFree), strconv.Itoa(len(h.Environments)), h.Version})
	}
	c.table([]string{"HOST", "STATE", "RESERVED", "USED", "CPU", "DISK FREE", "ENVIRONMENTS", "VERSION"}, rows)
	if len(view.Components) > 0 {
		c.say("")
		rows = nil
		for _, name := range slices.Sorted(maps.Keys(view.Components)) {
			u := view.Components[name]
			learned, counts := "-", "reserve"
			if u.Learned > 0 {
				learned = size(u.Learned)
			}
			if u.CountsLearned {
				counts = "learned"
			}
			if u.Suggested > 0 {
				counts += ", better " + size(u.Suggested)
			}
			rows = append(rows, []string{name, strconv.Itoa(u.Containers), size(u.UsedAvg), size(u.UsedMax), size(u.Reserve), learned, size(u.Memory), counts})
		}
		c.table([]string{"COMPONENT", "CONTAINERS", "AVERAGE", "HIGHEST", "RESERVE", "LEARNED", "LIMIT", "COUNTS"}, rows)
	}
	if len(view.Queue) > 0 {
		c.say("")
		for i, e := range view.Queue {
			c.say("%d. %s waits for memory", i+1, e.Name)
		}
	}
	return nil
}

// done prints what an admin command did.
func (c *call) done(err error, format string, a ...any) error {
	if err != nil {
		return err
	}
	if c.json {
		c.printJSON(map[string]bool{"ok": true})
		return nil
	}
	c.say(format, a...)
	return nil
}

func (c *call) hostDrain() error {
	undo := c.flags.Bool("undo", false, "place environments on it again")
	args, cl, err := c.begin(1, 1)
	if err != nil {
		return err
	}
	err = cl.DrainHost(c.ctx, nobody, core.HostID(args[0]), !*undo)
	if *undo {
		return c.done(err, "%s takes environments again.", args[0])
	}
	return c.done(err, "%s takes no new environments. bento host ls shows what still runs there.", args[0])
}

func (c *call) hostRemove() error {
	c.confirmFlag()
	args, cl, err := c.begin(1, 1)
	if err != nil {
		return err
	}
	if err := c.confirm("Forget the host " + args[0] + "? Its environments move to other hosts."); err != nil {
		return err
	}
	return c.done(cl.RemoveHost(c.ctx, nobody, core.HostID(args[0])), "%s is removed.", args[0])
}

func (c *call) tokenList() error {
	_, cl, err := c.begin(0, 0)
	if err != nil {
		return err
	}
	tokens, err := cl.Tokens(c.ctx, nobody)
	if err != nil {
		return err
	}
	if c.json {
		c.printJSON(tokens)
		return nil
	}
	var rows [][]string
	for _, t := range tokens {
		purpose := t.Purpose
		if t.Platform {
			purpose += " (platform host)"
		}
		rows = append(rows, []string{t.ID, purpose, t.Identity.String(), orDash(t.Identity.Responsible), since(t.CreatedAt), until(t.ExpiresAt)})
	}
	c.table([]string{"ID", "PURPOSE", "IDENTITY", "RESPONSIBLE", "CREATED", "EXPIRES"}, rows)
	return nil
}

func (c *call) tokenCreate() error {
	ttl := c.flags.Duration("ttl", 0, "how long it is valid; the server decides when left out")
	responsible := c.flags.String("responsible", "", "`person` behind an agent; you when left out")
	platform := c.flags.Bool("platform", false, "for a runner: this host also runs the shared servers")
	args, err := c.parse(2, 2)
	if err != nil {
		return err
	}
	runner := args[0] == string(core.IdentityRunner)
	if *platform && !runner {
		return c.wrong("--platform is for a runner")
	}
	cl, err := c.client()
	if err != nil {
		return err
	}
	res, err := cl.CreateToken(c.ctx, nobody, core.TokenRequest{Kind: core.IdentityKind(args[0]), ID: args[1], Responsible: *responsible, TTL: core.Duration(*ttl), Platform: *platform})
	if err != nil {
		return err
	}
	if c.json {
		c.printJSON(res)
		return nil
	}
	fmt.Fprintf(c.Err, "Token for %s, valid %s. It is shown only now.\n", clean(res.Info.Identity.String()), validity(res.Info.ExpiresAt))
	if runner {
		if *platform {
			fmt.Fprintln(c.Err, "The host will run the shared servers and receive their admin passwords.")
		}
		server, _, err := c.connection()
		if err != nil {
			return err
		}
		fmt.Fprintf(c.Err, "On that host run this and enter the token:\n\n  %s\n\n", joinCommand(server))
	}
	c.say("%s", res.Token)
	return nil
}

func validity(t *time.Time) string {
	if t == nil {
		return "until it is revoked"
	}
	return "for " + span(time.Until(*t))
}

func (c *call) tokenRemove() error {
	args, cl, err := c.begin(1, 1)
	if err != nil {
		return err
	}
	return c.done(cl.DeleteToken(c.ctx, nobody, args[0]), "Token %s is revoked.", args[0])
}

func (c *call) secretList() error {
	_, cl, err := c.begin(0, 0)
	if err != nil {
		return err
	}
	secrets, err := cl.Secrets(c.ctx, nobody)
	if err != nil {
		return err
	}
	if c.json {
		c.printJSON(secrets)
		return nil
	}
	var rows [][]string
	for _, s := range secrets {
		changed := "not set"
		if !s.Missing {
			changed = since(s.UpdatedAt)
		}
		rows = append(rows, []string{s.Name, orDash(strings.Join(s.Grants, ", ")), orDash(strings.Join(s.UsedBy, ", ")), changed, orDash(s.UpdatedBy)})
	}
	c.table([]string{"NAME", "GRANTED TO", "USED BY", "CHANGED", "BY"}, rows)
	return nil
}

func (c *call) secretSet() error {
	grants := c.flags.String("grant", "", "`components` that may use it, separated by commas; default: those that may now")
	args, cl, err := c.begin(1, 1)
	if err != nil {
		return err
	}
	value, err := c.ReadSecret(c.ctx, "Value of "+args[0]+":")
	if err != nil {
		return err
	}
	if value == "" {
		return core.Errorf(core.ReasonInvalidRequest, "the value is empty")
	}
	req := core.SecretRequest{Value: value, Grants: splitList(*grants)}
	if *grants == "" { // a new value alone takes nothing away
		if known, err := findSecret(c.ctx, cl, args[0]); err != nil {
			return err
		} else if known != nil && !known.Missing {
			req.Grants = known.Grants
		} else if known != nil {
			req.Grants = known.UsedBy
		}
	}
	return c.done(cl.SetSecret(c.ctx, nobody, args[0], req), "%s is set. Components that may use it: %s.", args[0], orDash(strings.Join(req.Grants, ", ")))
}

// secretGrant changes who may use a secret without asking for its value.
func (c *call) secretGrant() error {
	args, cl, err := c.begin(1, 2)
	if err != nil {
		return err
	}
	req := core.SecretRequest{Grants: []string{}}
	if len(args) > 1 {
		req.Grants = splitList(args[1])
	}
	return c.done(cl.SetSecret(c.ctx, nobody, args[0], req), "Components that may use %s: %s.", args[0], orDash(strings.Join(req.Grants, ", ")))
}

func splitList(s string) []string {
	out := []string{}
	for part := range strings.SplitSeq(s, ",") {
		if part = strings.TrimSpace(part); part != "" {
			out = append(out, part)
		}
	}
	return out
}

func findSecret(ctx context.Context, cl core.Operations, name string) (*core.SecretInfo, error) {
	all, err := cl.Secrets(ctx, nobody)
	if err != nil {
		return nil, err
	}
	for i := range all {
		if all[i].Name == name {
			return &all[i], nil
		}
	}
	return nil, nil
}

// ReadSecret never takes a value from the command line, where every process on
// the machine and the shell history could read it.
func (a *App) ReadSecret(ctx context.Context, prompt string) (string, error) {
	if !a.Interactive {
		return interruptible(ctx, func() (string, error) {
			raw, err := io.ReadAll(io.LimitReader(a.In, 1<<20))
			return strings.TrimRight(string(raw), "\r\n"), err
		})
	}
	if echo(false) == nil {
		defer func() { _ = echo(true); fmt.Fprintln(a.Err) }()
	}
	return a.prompt(ctx, prompt)
}

func (c *call) secretRemove() error {
	c.confirmFlag()
	args, cl, err := c.begin(1, 1)
	if err != nil {
		return err
	}
	effect := "Nothing uses it."
	if known, err := findSecret(c.ctx, cl, args[0]); err != nil {
		return err
	} else if known != nil && len(known.UsedBy) > 0 {
		effect = "Without it these cannot start: " + strings.Join(known.UsedBy, ", ") + "."
	}
	if err := c.confirm("Delete the secret " + args[0] + "? " + effect); err != nil {
		return err
	}
	return c.done(cl.DeleteSecret(c.ctx, nobody, args[0]), "%s is deleted.", args[0])
}

func (c *call) egressList() error {
	_, cl, err := c.begin(0, 0)
	if err != nil {
		return err
	}
	calls, err := cl.RefusedEgress(c.ctx, nobody)
	if err != nil {
		return err
	}
	if c.json {
		c.printJSON(calls)
		return nil
	}
	if len(calls) == 0 {
		c.say("No outbound call was refused.")
		return nil
	}
	var rows [][]string
	for _, r := range calls {
		rows = append(rows, []string{r.Env, net.JoinHostPort(r.Host, strconv.Itoa(r.Port)), strconv.Itoa(r.Count), since(r.Last)})
	}
	c.table([]string{"ENVIRONMENT", "HOST", "CALLS", "LAST"}, rows)
	return nil
}

func (c *call) egressAllow() error  { return c.egress(false) }
func (c *call) egressRevoke() error { return c.egress(true) }

func (c *call) egress(remove bool) error {
	private := new(bool)
	if !remove {
		private = c.flags.Bool("private", false, "the host may have a private address")
	}
	args, err := c.parse(2, 2)
	if err != nil {
		return err
	}
	req := core.EgressRequest{Component: args[0], Host: args[1], Private: *private, Remove: remove}
	if host, port, err := net.SplitHostPort(args[1]); err == nil {
		n, err := strconv.Atoi(port)
		if err != nil || n < 1 || n > 65535 {
			return c.wrong("%q is not a port", port)
		}
		req.Host, req.Port = host, n
	}
	cl, err := c.client()
	if err != nil {
		return err
	}
	verb := "may call"
	if remove {
		verb = "may no longer call"
	}
	return c.done(cl.AllowEgress(c.ctx, nobody, req), "%s %s %s.", args[0], verb, args[1])
}
