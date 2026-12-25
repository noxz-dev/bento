package cli

import (
	"strings"

	"bento/internal/core"
)

func (c *call) dataList() error {
	if _, err := c.parse(0, 0); err != nil {
		return err
	}
	cl, err := c.client()
	if err != nil {
		return err
	}
	all, err := cl.SavedData(c.ctx, nobody)
	if err != nil {
		return err
	}
	if c.json {
		c.printJSON(all)
		return nil
	}
	if len(all) == 0 {
		c.say("Nothing is saved yet. Save the data of an environment with: bento data save <environment> <name>")
		return nil
	}
	var rows [][]string
	for _, d := range all {
		holds := strings.Join(d.Dependencies, ", ")
		if d.State != core.SavedReady {
			holds = "-"
		}
		rows = append(rows, []string{d.Name, string(d.State), holds, size(d.SizeBytes), d.From, name(d.CreatedBy)})
	}
	c.table([]string{"NAME", "STATE", "DATABASES", "SIZE", "SAVED FROM", "SAVED BY"}, rows)
	for _, d := range all {
		if d.Problem != "" {
			c.warn("%s: %s", d.Name, d.Problem)
		}
	}
	return nil
}

func (c *call) dataSave() error {
	f := c.changeFlags()
	args, err := c.parse(2, 2)
	if err != nil {
		return err
	}
	cl, err := c.client()
	if err != nil {
		return err
	}
	res, err := cl.SaveData(c.ctx, nobody, args[0], core.SaveDataRequest{Name: args[1], DryRun: *f.dryRun})
	if err != nil || *f.dryRun || *f.noWait {
		return c.settle(res, err, f)
	}
	st, done, err := c.follow(res.Name, nil, *f.timeout)
	if err != nil {
		return err
	}
	// The environment is ready again also when the copy failed.
	all, err := cl.SavedData(c.ctx, nobody)
	if err != nil {
		return err
	}
	for _, d := range all {
		if d.Name == args[1] && d.State == core.SavedFailed {
			return core.Errorf(core.ReasonProvisionFailed, "the data was not saved: %s", d.Problem)
		}
	}
	return c.report(st, done)
}

func (c *call) dataRemove() error {
	c.confirmFlag()
	args, err := c.parse(1, 1)
	if err != nil {
		return err
	}
	cl, err := c.client()
	if err != nil {
		return err
	}
	all, err := cl.SavedData(c.ctx, nobody)
	if err != nil {
		return err
	}
	question := "Delete the saved data " + args[0] + "?"
	for _, d := range all {
		if d.Name == args[0] && len(d.Environments) > 0 {
			question = strings.Join(d.Environments, ", ") + " started with " + args[0] + ". They keep their data, but a reset makes them empty. Delete it?"
		}
	}
	if err := c.confirm(question); err != nil {
		return err
	}
	return c.done(cl.DeleteSavedData(c.ctx, nobody, args[0]), "The saved data %s is deleted.", args[0])
}
