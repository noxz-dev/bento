package cli

import (
	"time"

	"bento/internal/core"
)

func (c *call) showSystem() error {
	_, cl, err := c.begin(0, 0)
	if err != nil {
		return err
	}
	s, err := cl.System(c.ctx, nobody)
	if err != nil {
		return err
	}
	if c.json {
		c.printJSON(s)
		return nil
	}
	c.say("bento %s (%s, %s), up since %s", s.Version, short12(s.Build), s.Platform, s.StartedAt.Local().Format("2006-01-02 15:04"))
	snapshot := "never"
	if s.LastSnapshot != nil {
		snapshot = since(*s.LastSnapshot)
	}
	c.say("Last snapshot %s, to %s", snapshot, s.SnapshotTo)
	if s.CertificateEnds != nil {
		c.say("The certificate ends on %s", s.CertificateEnds.Local().Format(time.DateOnly))
	}
	c.say("")
	var rows [][]string
	for _, h := range s.Hosts {
		do := h.Manual
		if h.CanUpdate {
			do = "bento host update " + string(h.ID)
		}
		if h.Problem != "" {
			do = h.Problem
		}
		rows = append(rows, []string{string(h.ID), h.Version, orDash(short12(h.Build)), string(h.State), h.Docker, orDash(do)})
	}
	c.table([]string{"HOST", "VERSION", "BUILD", "STATE", "DOCKER", "NEXT"}, rows)
	for _, a := range s.Alerts {
		c.say("\nALERT since %s: %s\n  %s", a.Since.Local().Format("2006-01-02 15:04"), a.Title, a.Text)
	}
	for _, n := range s.Notices {
		c.say("\n%s: %s\n  %s", n.Level, n.Title, n.Text)
	}
	return nil
}

func short12(id string) string { return id[:min(12, len(id))] }

func (c *call) snapshot() error {
	_, cl, err := c.begin(0, 0)
	if err != nil {
		return err
	}
	return c.done(cl.Snapshot(c.ctx, nobody), "The database is saved.")
}

func (c *call) hostUpdate() error {
	all := c.flags.Bool("all", false, "every runner that differs from the control service, one after the other")
	args, err := c.parse(0, 1)
	if err != nil {
		return err
	}
	if *all == (len(args) == 1) {
		return c.wrong("name one host, or use --all")
	}
	cl, err := c.client()
	if err != nil {
		return err
	}
	if !*all {
		h, err := c.updateRunner(cl, core.HostID(args[0]))
		return c.done(err, "%s runs bento %s.", h.ID, h.Version)
	}
	s, err := cl.System(c.ctx, nobody)
	if err != nil {
		return err
	}
	updated, manual := []core.HostID{}, map[core.HostID]string{}
	for _, h := range s.Hosts {
		switch {
		case h.CanUpdate:
			if h, err = c.updateRunner(cl, h.ID); err != nil {
				return err
			}
			updated = append(updated, h.ID)
			if !c.json {
				c.say("%s runs bento %s.", h.ID, h.Version)
			}
		case h.Manual != "":
			manual[h.ID] = h.Manual
			if !c.json {
				c.say("%s: %s", h.ID, h.Manual)
			}
		}
	}
	if c.json {
		c.printJSON(map[string]any{"updated": updated, "manual": manual})
	} else if len(updated) == 0 {
		c.say("There is nothing to update from here.")
	}
	return nil
}

// updateRunner waits until the runner is back, so that a program that does not
// work stops at the first host.
func (c *call) updateRunner(cl core.Operations, id core.HostID) (h core.HostVersion, err error) {
	if err := cl.UpdateHost(c.ctx, nobody, id); err != nil {
		return h, err
	}
	for deadline := time.Now().Add(2 * time.Minute); time.Now().Before(deadline); {
		select {
		case <-c.ctx.Done():
			return h, c.ctx.Err()
		case <-time.After(time.Second):
		}
		s, err := cl.System(c.ctx, nobody)
		if err != nil {
			return h, err
		}
		for _, h = range s.Hosts {
			if h.ID != id || !h.Connected {
				continue
			}
			if h.State == core.VersionCurrent {
				return h, nil
			}
			if h.Problem != "" {
				return h, core.Errorf(core.ReasonConflict, "%s went back to bento %s: %s", id, h.Version, h.Problem)
			}
		}
	}
	return h, core.Errorf(core.ReasonConflict, "%s is not back after two minutes; look at journalctl -u bento-runner there", id)
}
