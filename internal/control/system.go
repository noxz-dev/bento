package control

import (
	"cmp"
	"context"
	"crypto/tls"
	"crypto/x509"
	"fmt"
	"slices"
	"strings"
	"time"

	"bento/internal/build"
	"bento/internal/core"
	"bento/internal/secret"
)

const endsSoon = 21 * 24 * time.Hour

func (s *Service) System(ctx context.Context, actor core.Identity) (core.SystemView, error) {
	if err := admin(actor); err != nil {
		return core.SystemView{}, err
	}
	cfg := s.Config()
	out := core.SystemView{
		Version: s.Version, Build: build.ID(), Platform: build.Platform, StartedAt: s.started,
		Hosts: []core.HostVersion{}, Alerts: []core.Alert{}, Notices: []core.Notice{},
		SnapshotTo: cmp.Or(cfg.Blob.Bucket, cfg.Blob.Dir), KeyFile: cfg.KeyFile, CatalogFile: cfg.Catalog,
	}
	hosts, err := s.Store.Hosts(ctx)
	if err != nil {
		return out, err
	}
	var old []string
	for _, h := range hosts {
		_, connected := s.Pool.Runner(h.ID)
		v := s.hostVersion(h, connected)
		if v.State == core.VersionOutdated || v.State == core.VersionUnknown {
			old = append(old, string(h.ID))
		}
		out.Hosts = append(out.Hosts, v)
	}
	slices.SortFunc(out.Hosts, func(a, b core.HostVersion) int { return cmp.Compare(a.ID, b.ID) })
	if s.Alerts != nil {
		alerts, err := s.Alerts(ctx)
		if err != nil {
			return out, err
		}
		out.Alerts = append(out.Alerts, alerts...)
	}
	if s.LastSnapshot != nil {
		if at := s.LastSnapshot(); !at.IsZero() {
			out.LastSnapshot = &at
		}
	}

	note := func(kind, level, title, format string, a ...any) {
		out.Notices = append(out.Notices, core.Notice{Kind: kind, Level: level, Title: title, Text: fmt.Sprintf(format, a...)})
	}
	if s.Files != nil {
		f := s.Files()
		out.ConfigFile = f.Path
		if f.Error != "" {
			note("config", "error", "The changed config or catalog is not used",
				"Bento keeps working with the values from before %s. A restart would fail until this is corrected: %s", f.Since.Local().Format("2006-01-02 15:04"), f.Error)
		}
		if len(f.Restart) > 0 {
			note("restart", "warning", "Changed settings wait for a restart",
				"New values of %s in %s count after sudo systemctl restart bento.", strings.Join(f.Restart, ", "), f.Path)
		}
	}
	if !cfg.InsecureTLS {
		if end, err := certificateEnd(cfg.Certificate.Cert, cfg.Certificate.Key); err != nil {
			note("certificate", "error", "The certificate cannot be read", "Bento keeps using the one it has read before. The next start of the control service fails: %s", err)
		} else {
			out.CertificateEnds = &end
			ending(note, "certificate", "The certificate", end, "Replace "+cfg.Certificate.Cert+" and its key. Bento takes them over within a minute.")
		}
	}
	if end, err := time.ParseInLocation(time.DateOnly, cfg.Git.TokenExpires, time.Local); err == nil {
		out.GitTokenEnds = &end
		ending(note, "git-token", "The token of the Git host", end, "Make a new one, put it into "+cfg.Git.TokenFile+", and set git.token_expires.")
	}
	if !cfg.Alerts.ReachOperators() {
		note("alerts", "warning", "Alerts reach nobody", "They are only on this page and in the log. Set alerts.webhook, or alerts.smtp with alerts.operators, in the config.")
	}
	if cfg.Blob.LostWith(cfg.DataDir) {
		note("snapshots", "warning", "Snapshots stay on this server", "They are in %s and are lost together with it. Set blob.bucket in the config, and keep a copy of %s elsewhere: a restore needs both.", cfg.Blob.Dir, cfg.KeyFile)
	}
	secrets, err := s.Secrets(ctx, actor)
	if err != nil {
		return out, err
	}
	var missing, refused []string
	for _, x := range secrets {
		if x.Missing {
			missing = append(missing, x.Name)
			continue
		}
		for _, name := range x.UsedBy {
			if !slices.Contains(x.Grants, name) {
				refused = append(refused, name+" ("+x.Name+")")
			}
		}
	}
	if len(missing) > 0 {
		note("secret", "warning", "Secrets are missing", "The catalog uses %s, and nobody has set a value. The components that need them cannot start.", strings.Join(missing, ", "))
	}
	if len(refused) > 0 {
		note("secret", "warning", "Components may not read their secrets", "These use a secret that is not granted to them, so they cannot start: %s.", strings.Join(refused, ", "))
	}
	if keys, err := secret.LoadKeys(cfg.KeyFile, false); err == nil && len(keys) > 1 {
		note("key", "warning", "The key file holds more than one key", "Run sudo bento secret rotate-key on the server. It encrypts every secret with the first key and removes the others.")
	}
	if err := s.hostTokens(ctx, out.Hosts, note); err != nil {
		return out, err
	}
	envs, err := s.Store.Environments(ctx, false)
	if err != nil {
		return out, err
	}
	var behind []string
	for _, e := range envs {
		if !alive(e) {
			continue
		}
		rev, err := s.Store.Revision(ctx, e.ID, e.Revision)
		if err != nil {
			return out, err
		}
		if len(s.oldCatalog(rev)) > 0 {
			behind = append(behind, e.Name)
		}
	}
	if len(behind) > 0 {
		note("catalog", "info", "Environments run an older catalog", "%s started before the last change of %s. Refresh them to take it over.", strings.Join(behind, ", "), cfg.Catalog)
	}
	if len(old) > 0 {
		note("version", "info", "Runners differ from the control service", "%s: another build of bento than the control service, which is %s.", strings.Join(old, ", "), s.Version)
	}
	return out, nil
}

// hostTokens reports runners that cannot renew their token or have none any more.
func (s *Service) hostTokens(ctx context.Context, hosts []core.HostVersion, note func(kind, level, title, format string, a ...any)) error {
	tokens, err := s.Store.Tokens(ctx)
	if err != nil {
		return err
	}
	for _, h := range hosts {
		var last *core.Token
		for i, t := range tokens {
			if t.Purpose == string(core.IdentityRunner) && t.Identity.ID == string(h.ID) && (last == nil || last.CreatedAt.Before(t.CreatedAt)) {
				last = &tokens[i]
			}
		}
		again := fmt.Sprintf("Run bento token create runner %s, and then bento runner join on the host. If the host is gone, remove it with bento host rm %s.", h.ID, h.ID)
		switch {
		case last == nil && !h.Connected:
			note("host-token", "warning", "The host "+string(h.ID)+" has no token", "Its runner cannot connect. %s", again)
		case last != nil && last.ExpiresAt != nil:
			ending(note, "host-token", "The token of the host "+string(h.ID), *last.ExpiresAt, "Its runner renews it every day while it is connected. After that date it has to join again. "+again)
		}
	}
	return nil
}

func ending(note func(kind, level, title, format string, a ...any), kind, what string, end time.Time, fix string) {
	left := time.Until(end)
	switch {
	case left <= 0:
		note(kind, "error", what+" has expired", "It ended on %s. %s", end.Local().Format(time.DateOnly), fix)
	case left < endsSoon:
		note(kind, "warning", what+" expires soon", "It ends on %s. %s", end.Local().Format(time.DateOnly), fix)
	}
}

func certificateEnd(cert, key string) (time.Time, error) {
	pair, err := tls.LoadX509KeyPair(cert, key)
	if err != nil {
		return time.Time{}, err
	}
	leaf, err := x509.ParseCertificate(pair.Certificate[0])
	if err != nil {
		return time.Time{}, err
	}
	return leaf.NotAfter, nil
}

func (s *Service) hostVersion(h core.Host, connected bool) core.HostVersion {
	v := core.HostVersion{ID: h.ID, Version: h.Version, Build: h.Build, Platform: h.Arch, Docker: h.DockerVersion, Connected: connected, StartedAt: h.StartedAt, Problem: h.UpdateProblem}
	switch {
	case h.Build == "":
		v.State = core.VersionUnknown
	case h.Build == build.ID():
		v.State = core.VersionCurrent
	case h.Arch != build.Platform && h.Version == s.Version:
		v.State = core.VersionOther
	default:
		v.State = core.VersionOutdated
	}
	switch {
	case v.State == core.VersionCurrent || v.State == core.VersionOther:
	case !connected:
		v.Manual = "It is not connected. Start its runner first."
	case v.State == core.VersionUnknown:
		v.Manual = "This runner is too old to update itself. Run sudo ./bento update on the host, once."
	case !h.SelfUpdate:
		v.Manual = "Replace the program on the host and start the runner again."
	case h.Arch != build.Platform:
		v.Manual = fmt.Sprintf("The control service has a program for %s only. Build bento %s for %s and run sudo ./bento update on the host.", build.Platform, s.Version, h.Arch)
	default:
		v.CanUpdate = s.UpdateRunner != nil
	}
	return v
}

func (s *Service) UpdateHost(ctx context.Context, actor core.Identity, id core.HostID) error {
	if err := s.adminWork(actor); err != nil {
		return err
	}
	hosts, err := s.Store.Hosts(ctx)
	if err != nil {
		return err
	}
	i := slices.IndexFunc(hosts, func(h core.Host) bool { return h.ID == id })
	if i < 0 {
		return core.Errorf(core.ReasonNotFound, "host %s does not exist", id)
	}
	_, connected := s.Pool.Runner(id)
	switch v := s.hostVersion(hosts[i], connected); {
	case v.CanUpdate:
	case v.Manual == "":
		return core.Errorf(core.ReasonConflict, "host %s runs bento %s already", id, v.Version)
	default:
		return core.Errorf(core.ReasonConflict, "host %s cannot be updated from here. %s", id, v.Manual)
	}
	if err := s.note(ctx, actor, "Updates the runner of host %s from bento %s to %s", id, hosts[i].Version, s.Version); err != nil {
		return err
	}
	return s.UpdateRunner(ctx, id)
}

func (s *Service) Snapshot(ctx context.Context, actor core.Identity) error {
	if err := s.adminWork(actor); err != nil {
		return err
	}
	if s.TakeSnapshot == nil {
		return core.Errorf(core.ReasonNotFound, "this installation takes no snapshots")
	}
	if err := s.TakeSnapshot(ctx); err != nil {
		return core.Wrap(core.ReasonInternal, err, "the snapshot failed")
	}
	return s.note(ctx, actor, "Took a snapshot")
}
