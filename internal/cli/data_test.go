package cli

import (
	"testing"

	"bento/internal/core"
)

// The environment is ready again also when it could not move.
func TestMoveSaysWhetherItMoved(t *testing.T) {
	f := setup(t)
	at := func(host core.HostID) core.Status {
		return core.Status{Summary: core.Summary{Name: "shop", State: core.StateReady, Host: host}}
	}
	f.ops.Set("Describe", at("h1"))
	f.ops.Set("Move", core.ChangeResult{Name: "shop"})
	f.ops.Set("Wait", core.WaitResult{Done: true, Status: at("h2")})
	f.run(0, "move", "shop", "h2")
	if c := f.ops.Calls("Move"); len(c) != 1 || c[0].Args[1] != (core.MoveRequest{Host: "h2"}) {
		t.Errorf("calls %+v", c)
	}
	f.ops.Set("Wait", core.WaitResult{Done: true, Status: at("h1")})
	f.ops.Set("Capacity", core.CapacityView{Moves: []core.Event{{EnvName: "shop", Message: "Stays on host h1: host h2 has no room any more"}}})
	f.run(1, "move", "shop")
	contains(t, f.err.String(), "host h2 has no room any more")
}

func TestSavedData(t *testing.T) {
	f := setup(t)
	contains(t, f.run(0, "data", "ls"), "Nothing is saved yet")

	f.ops.Set("SaveData", core.ChangeResult{Name: "shop"})
	f.ops.Set("Wait", core.WaitResult{Done: true, Status: core.Status{Summary: core.Summary{Name: "shop", State: core.StateReady}}})
	f.ops.Set("SavedData", []core.SavedDataView{{Name: "orders", State: core.SavedReady, Dependencies: []string{"postgres"}, From: "shop", Environments: []string{"other"}}})
	f.run(0, "data", "save", "shop", "orders")
	contains(t, f.run(0, "data", "ls"), "postgres")

	// The environment runs again, but nothing was saved.
	f.ops.Set("SavedData", []core.SavedDataView{{Name: "orders", State: core.SavedFailed, Problem: "the disk is full", Environments: []string{"other"}}})
	f.run(1, "data", "save", "shop", "orders")
	contains(t, f.err.String(), "the disk is full")

	f.run(1, "data", "rm", "orders")
	if len(f.ops.Calls("DeleteSavedData")) != 0 {
		t.Error("deleted without an answer")
	}
	f.run(0, "data", "rm", "orders", "--yes")
	if c := f.ops.Calls("DeleteSavedData"); len(c) != 1 || c[0].Args[0] != "orders" {
		t.Errorf("%+v", c)
	}

	f.ops.Set("ResetData", core.ChangeResult{Name: "shop"})
	f.run(0, "reset-data", "shop", "--data", "orders", "--dry-run")
	f.run(0, "reset-data", "shop", "--empty", "--yes")
	calls := f.ops.Calls("ResetData")
	if calls[0].Args[1] != (core.ResetRequest{Data: "orders", DryRun: true}) || calls[len(calls)-1].Args[1] != (core.ResetRequest{Empty: true, Confirm: true}) {
		t.Errorf("%+v", calls)
	}
}
