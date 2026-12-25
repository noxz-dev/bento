package observe

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"

	"bento/internal/core"
	"bento/internal/hygiene"
)

const (
	alertsKey = "alerts"

	runnerSilence = 3 * time.Minute
	gitSilence    = 10 * time.Minute

	minCapacity  = 0.10
	minDisk      = 0.15
	hysteresis   = 0.02 // a value has to recover by this much before an alert ends
	tokenWarning = 14 * 24 * time.Hour
	certWarning  = 14 * 24 * time.Hour
)

// Audience is who hears about an alert.
type Audience string

const (
	Operators Audience = "operators"
	People    Audience = "people" // with work in the environment
)

// Rule is one row of the alert table.
type Rule struct {
	Name     string
	Audience Audience
	// After is how long the condition has to hold.
	After time.Duration
	// Check lists what the condition holds for. known is false when the facts do
	// not say; then alerts are neither raised nor ended.
	Check func(f Facts) (found []Finding, known bool)
}

// Finding is one thing a condition holds for.
type Finding struct {
	Key     string // tells findings of one rule apart, "" when there is only one
	Subject string
	Body    string
	// Since is when the condition began, when that is known better than from the
	// first evaluation that saw it.
	Since time.Time
	// Unclear: neither true nor false now. An alert that is out stays out.
	Unclear bool
	Env     *core.Environment // for People
}

// Rules is the alert table. "Control process unreachable for 2 minutes" is
// missing: only the runners can see that, so package runner raises it.
var Rules = []Rule{
	{"runner-silent", Operators, runnerSilence, runnerSilent},
	{"snapshot-old", Operators, snapshotAge, snapshotOld},
	{"git-unreachable", Operators, gitSilence, gitUnreachable},
	{"registry-unreachable", Operators, 10 * time.Minute, registryUnreachable},
	// Two checks in a row, so that a restart of the server alone alerts nobody.
	{"shared-down", Operators, time.Minute, sharedDown},
	{"capacity-low", Operators, 0, capacityLow},
	{"queue-long", Operators, 30 * time.Minute, queueLong},
	{"environment-failed", People, 0, environmentFailed},
	{"environment-degraded", People, 15 * time.Minute, environmentDegraded},
	{"git-token-rejected", Operators, 0, tokenRejected},
	{"git-token-expiring", Operators, 0, tokenExpiring},
	{"certificate-expiring", Operators, 0, certificateExpiring},
	{"disk-low", Operators, 0, diskLow},
	{"baseline-failed", Operators, 0, baselineFailed},
	{"sweep-halted", Operators, 0, sweepHalted},
}

// silence is a finding about something that has to report regularly and last
// did at the given time. Nobody could report while this process was down, so
// until it has run for the delay, an old report is unclear.
func silence(f Facts, last time.Time, delay time.Duration, n Finding) Finding {
	n.Since = last
	if last.IsZero() {
		n.Since = f.Started
	}
	n.Unclear = f.Now.Sub(last) >= delay && f.Now.Sub(f.Started) < delay
	return n
}

func runnerSilent(f Facts) (found []Finding, known bool) {
	for _, h := range f.Hosts {
		found = append(found, silence(f, h.LastHeartbeat, runnerSilence, Finding{
			Key: string(h.ID), Subject: "Host " + string(h.ID) + " is silent",
			Body: fmt.Sprintf("The runner on host %s has not answered since %s. Its environments move to other hosts if there is room. Check the host and the service bento-runner.", h.ID, clock(h.LastHeartbeat)),
		}))
	}
	return found, f.HostsErr == nil
}

func snapshotOld(f Facts) ([]Finding, bool) {
	last := "No snapshot was ever taken."
	if !f.Snapshot.IsZero() {
		last = "The last snapshot is from " + clock(f.Snapshot) + "."
	}
	return []Finding{silence(f, f.Snapshot, snapshotAge, Finding{Subject: "Snapshots fail",
		Body: last + " If the server is lost now, every change since then is lost. Check the bucket and the log of the control service."})}, true
}

func gitUnreachable(f Facts) ([]Finding, bool) {
	if f.Git.TokenRejected { // has its own alert
		return nil, true
	}
	var why []string
	for _, repo := range slices.Sorted(maps.Keys(f.Git.Failing)) {
		why = append(why, string(repo)+": "+f.Git.Failing[repo])
	}
	body := "Not every repository could be read since " + clock(f.Git.LastPoll) + ". Environments stay as they are and follow no pull requests."
	if len(why) > 0 {
		body += "\n" + strings.Join(why, "\n")
	}
	return []Finding{silence(f, f.Git.LastPoll, gitSilence, Finding{Subject: "The Git host cannot be read", Body: body})}, true
}

func registryUnreachable(f Facts) ([]Finding, bool) {
	if f.RegistryErr == nil {
		return nil, true
	}
	return []Finding{{Subject: "The registry cannot be read", Body: "New images are not found, so updates wait. " + f.RegistryErr.Error()}}, true
}

func sharedDown(f Facts) (found []Finding, known bool) {
	for _, name := range slices.Sorted(maps.Keys(f.Shared)) {
		if h := f.Shared[name]; !h.OK {
			found = append(found, Finding{Key: name, Subject: "The shared server " + name + " is down",
				Body: "Every environment that uses " + name + " is affected. " + h.Message + "\nRun bento doctor on the server."})
		}
	}
	return found, len(f.Shared) > 0 || f.Now.Sub(f.Started) > startGrace // the first check takes a while
}

// low reports a share below limit. One that has only just recovered is unclear.
func low(share, limit float64, f Finding) []Finding {
	switch {
	case share < limit:
		return []Finding{f}
	case share < limit+hysteresis:
		f.Unclear = true
		return []Finding{f}
	}
	return nil
}

func capacityLow(f Facts) ([]Finding, bool) {
	var total, reserved int64
	for _, h := range f.Hosts {
		if h.Connected && !h.Draining {
			total += h.Capacity
			reserved += h.Reserved
		}
	}
	if f.HostsErr != nil || total == 0 { // without hosts, runner-silent speaks
		return nil, false
	}
	free := float64(total-reserved) / float64(total)
	return low(free, minCapacity, Finding{Subject: "Memory for environments runs out",
		Body: fmt.Sprintf("%d%% of the capacity is free, %d MiB. New environments will queue. Add a host or lower the reservations.", int(100*free), (total-reserved)>>20)}), true
}

func queueLong(f Facts) (found []Finding, known bool) {
	for _, e := range f.Environments {
		if e.QueuedAt != nil && e.Goal == core.GoalRunning {
			waits, why := "memory", "no host has room for it. Stop or destroy others, or add a host."
			if e.Problem != nil && e.Problem.Reason == core.ReasonNoHost {
				waits, why = "a host", "no connected host takes environments. Start bento runner on a host, or add one."
			}
			found = append(found, Finding{Key: string(e.ID), Since: *e.QueuedAt, Subject: "Environment " + e.Name + " waits for " + waits,
				Body: fmt.Sprintf("%s has been queued since %s, because %s", e.Name, clock(*e.QueuedAt), why)})
		}
	}
	return found, f.EnvironmentsErr == nil
}

// moving: a new attempt runs, so the last result neither holds nor is over.
func moving(e core.Environment) bool { return e.Goal == core.GoalRunning && !e.State.Settled() }

func environmentFailed(f Facts) (found []Finding, known bool) {
	return environments(f, core.StateFailed, "Environment %s failed")
}

func environmentDegraded(f Facts) (found []Finding, known bool) {
	return environments(f, core.StateDegraded, "Environment %s is degraded")
}

func environments(f Facts, state core.State, subject string) (found []Finding, known bool) {
	for i := range f.Environments {
		e := &f.Environments[i]
		if e.State != state && !moving(*e) {
			continue
		}
		n := Finding{Key: string(e.ID), Env: e, Unclear: e.State != state, Subject: fmt.Sprintf(subject, e.Name)}
		if p := e.Problem; p != nil && !n.Unclear {
			n.Body = fmt.Sprintf("%s\n%s (%s)", p.Message, p.Reason.Info().Hint, p.Reason)
		}
		found = append(found, n)
	}
	return found, f.EnvironmentsErr == nil
}

func tokenRejected(f Facts) ([]Finding, bool) {
	if !f.Git.TokenRejected {
		return nil, !f.Git.LastPoll.IsZero() // only a pass that succeeded proves the token
	}
	return []Finding{{Subject: "The Git host rejects the token", Body: "Environments stay as they are and follow no pull requests. Create a new token and write it to git.token_file; bento reads it at once."}}, true
}

func tokenExpiring(f Facts) ([]Finding, bool) {
	if f.TokenExpires.IsZero() || f.Now.Before(f.TokenExpires.Add(-tokenWarning)) {
		return nil, true
	}
	return []Finding{{Subject: "The token of the Git host expires",
		Body: "It ends on " + f.TokenExpires.Format(time.DateOnly) + ". Create a new token, write it to git.token_file and set git.token_expires; bento takes both over without a restart."}}, true
}

func certificateExpiring(f Facts) ([]Finding, bool) {
	if f.CertificateEnds.IsZero() || f.Now.Before(f.CertificateEnds.Add(-certWarning)) {
		return nil, true
	}
	return []Finding{{Subject: "The certificate expires",
		Body: "It ends on " + f.CertificateEnds.Format(time.DateOnly) + ". After that no browser opens an environment or the dashboard. Replace the files certificate.cert and certificate.key; bento takes them over without a restart. If they are new already, its log says why it does not use them."}}, true
}

func diskLow(f Facts) (found []Finding, known bool) {
	for _, h := range f.Hosts {
		if h.DiskTotal <= 0 { // not reported yet
			found = append(found, Finding{Key: string(h.ID), Unclear: true})
			continue
		}
		free := float64(h.DiskFree) / float64(h.DiskTotal)
		role := ""
		if h.Platform {
			role = " The shared servers keep their data there."
		}
		found = append(found, low(free, minDisk, Finding{Key: string(h.ID), Subject: "The disk of host " + string(h.ID) + " fills up",
			Body: fmt.Sprintf("%d%% is free, %d GiB.%s Remove unused images with docker image prune, or enlarge the disk.", int(100*free), h.DiskFree>>30, role)})...)
	}
	return found, f.HostsErr == nil
}

func baselineFailed(f Facts) ([]Finding, bool) {
	if c := f.Baseline; !c.FinishedAt.IsZero() && !c.OK {
		return []Finding{{Subject: "The newest main images do not run together",
			Body: "The check of " + clock(c.FinishedAt) + " failed. New environments keep using the previous baseline. " + c.Message}}, f.BaselineErr == nil
	}
	return nil, f.BaselineErr == nil
}

func sweepHalted(f Facts) ([]Finding, bool) {
	if !f.Sweep.Halted {
		return nil, f.SweepErr == nil
	}
	return []Finding{{Subject: "The orphan sweep stopped itself",
		Body: "It found more than it may remove without a person, or something that still runs. If these really belong to no environment, an admin can confirm the sweep:\n" + strings.Join(f.Sweep.Orphans, "\n")}}, f.SweepErr == nil
}

func clock(t time.Time) string {
	if t.IsZero() {
		return "the start"
	}
	return t.Local().Format("2006-01-02 15:04 MST")
}

// ---- evaluation -------------------------------------------------------------------

// alert is what is remembered about a finding, over restarts, so that nobody
// hears about the same thing twice.
type alert struct {
	Since  time.Time `json:"since"`
	Raised bool      `json:"raised,omitempty"`
	// What the end of the alert has to say, and to whom.
	Audience string     `json:"audience,omitempty"`
	To       []string   `json:"to,omitempty"`
	Subject  string     `json:"subject,omitempty"`
	Body     string     `json:"body,omitempty"`
	Env      core.EnvID `json:"env,omitempty"`
}

// Evaluate checks every rule once. An alert is sent once when it is raised and
// once when it is over. What cannot be delivered is tried again next time.
func (o *Observer) Evaluate(ctx context.Context) error {
	select {
	case o.alerting <- struct{}{}:
		defer func() { <-o.alerting }()
	case <-ctx.Done():
		return ctx.Err()
	}
	f := o.facts(ctx)
	f.RegistryErr = o.probeRegistry(ctx)
	o.repositories(f.Git, f.Now)
	if ctx.Err() != nil {
		return ctx.Err()
	}

	before := map[string]alert{}
	raw, ok, err := o.Store.KV(ctx, alertsKey)
	if err != nil {
		return err
	}
	if ok && len(raw) > 0 {
		if err := json.Unmarshal(raw, &before); err != nil {
			return core.Wrap(core.ReasonInternal, err, "read the open alerts")
		}
	}
	after := map[string]alert{}
	var errs []error
	for _, r := range Rules {
		errs = append(errs, o.evaluate(ctx, r, f, before, after))
	}
	if now, err := json.Marshal(after); err != nil {
		errs = append(errs, err)
	} else if string(now) != string(raw) {
		errs = append(errs, o.Store.SetKV(ctx, alertsKey, now))
	}
	return errors.Join(errs...)
}

// Open lists the alerts that are out, the oldest first. One that could not be
// delivered is among them.
func (o *Observer) Open(ctx context.Context) ([]core.Alert, error) {
	raw, ok, err := o.Store.KV(ctx, alertsKey)
	if err != nil || !ok || len(raw) == 0 {
		return nil, err
	}
	known := map[string]alert{}
	if err := json.Unmarshal(raw, &known); err != nil {
		return nil, core.Wrap(core.ReasonInternal, err, "read the open alerts")
	}
	channels := o.Config().Alerts
	var out []core.Alert
	for key, a := range known {
		if a.Subject == "" { // not long enough yet
			continue
		}
		rule, _, _ := strings.Cut(key, "/")
		x := core.Alert{Rule: rule, Title: a.Subject, Text: a.Body, Since: a.Since, Delivered: a.Raised && channels.ReachOperators()}
		if a.Env != "" {
			x.Environment = a.Audience
			x.Delivered = a.Raised && (channels.Chat() || channels.SMTP != "" && len(a.To) > 0)
		}
		out = append(out, x)
	}
	slices.SortFunc(out, func(a, b core.Alert) int {
		return cmp.Or(a.Since.Compare(b.Since), cmp.Compare(a.Rule+a.Title, b.Rule+b.Title))
	})
	return out, nil
}

func (o *Observer) evaluate(ctx context.Context, r Rule, f Facts, before, after map[string]alert) error {
	var errs []error
	found, known := r.Check(f)
	open := map[string]alert{}
	for key, a := range before {
		if rule, _, _ := strings.Cut(key, "/"); rule == r.Name {
			open[key] = a
		}
	}
	if !known {
		maps.Copy(after, open)
		return nil
	}
	for _, n := range found {
		key := r.Name + "/" + n.Key
		a, seen := open[key]
		delete(open, key)
		if n.Unclear {
			if seen {
				after[key] = a
			}
			continue
		}
		if !seen {
			a.Since = f.Now
		}
		if !n.Since.IsZero() {
			a.Since = n.Since
		}
		holds := f.Now.Sub(a.Since) >= r.After
		switch {
		case !holds && a.Raised: // it began anew, so what was raised is over
			open[key] = a
			continue
		case holds && !a.Raised:
			a.Audience, a.Subject, a.Body = string(Operators), n.Subject, strings.TrimSpace(n.Body)
			if r.Audience == People {
				a.Audience, a.To, a.Env = n.Env.Name, hygiene.Recipients(*n.Env), n.Env.ID
			}
			o.Log.Warn("alert", "rule", r.Name, "subject", n.Subject)
			err := o.send(ctx, core.Notification{Audience: a.Audience, To: a.To, Subject: n.Subject, Body: a.Body})
			a.Raised = err == nil
			errs = append(errs, err)
		}
		if a.Raised || n.Since.IsZero() { // otherwise the facts know when it began
			after[key] = a
		}
	}
	for _, key := range slices.Sorted(maps.Keys(open)) {
		a := open[key]
		if !a.Raised || a.Env != "" && gone(f, a.Env) { // nobody waits for news of a destroyed environment
			continue
		}
		o.Log.Info("alert is over", "rule", r.Name, "subject", a.Subject)
		if err := o.send(ctx, core.Notification{Audience: a.Audience, To: a.To, Subject: a.Subject, Body: "This is over since " + clock(f.Now) + ".", Resolved: true}); err != nil {
			errs = append(errs, err)
			after[key] = a
		}
	}
	return errors.Join(errs...)
}

func gone(f Facts, id core.EnvID) bool {
	return !slices.ContainsFunc(f.Environments, func(e core.Environment) bool { return e.ID == id && e.Goal != core.GoalDestroyed })
}

func (o *Observer) send(ctx context.Context, n core.Notification) error {
	ctx, cancel := context.WithTimeout(ctx, deliverTimeout)
	defer cancel()
	if err := o.Notifier.Notify(ctx, n); err != nil {
		return fmt.Errorf("alert %q: %w", n.Subject, err)
	}
	return nil
}
