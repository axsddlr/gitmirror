package app

import (
	"context"
	"errors"
	"strings"
	"testing"

	"gitmirror/internal/config"
	"gitmirror/internal/forge"
	"gitmirror/internal/state"
)

// addRuleOpt stores a rule added in the web UI with an explicit Actions
// policy (nil inherits the defaults).
func addRuleOpt(t *testing.T, a *App, name, dstRepo string, disableActions *bool) {
	t.Helper()
	err := a.UpdateUI(context.Background(), func(c *UIConfig) error {
		return c.PutRule(config.Rule{
			Name:           name,
			From:           config.Source{Forge: "src", Owner: "alice"},
			To:             config.Dest{Forge: "dst", Repo: dstRepo},
			DisableActions: disableActions,
		})
	})
	if err != nil {
		t.Fatal(err)
	}
}

func boolPtr(v bool) *bool { return &v }

// failSettings is a provider whose settings update always fails, like a token
// without admin rights.
type failSettings struct{ forge.Provider }

func (failSettings) UpdateRepoSettings(context.Context, string, string, forge.Settings) error {
	return errors.New("the token may not change repository settings")
}

// The sweep turns Actions off in the copies of every mirror whose policy says
// so, and reports the plan first.
func TestDisableActionsAll(t *testing.T) {
	f := newUIFixture(t)
	a := f.build(f.options())
	ctx := context.Background()
	addRuleOpt(t, a, "ui1", "mirrors/one", nil)
	k := seedPair(t, a, "ui1", "mirrors/one")
	if err := f.dst.AddRepo(forge.Repo{Owner: "mirrors", Name: "one", DefaultBranch: "main"}); err != nil {
		t.Fatal(err)
	}
	if err := a.Store.MarkOwned(ctx, k.DstForge, k.DstRepo, state.OwnedCreated); err != nil {
		t.Fatal(err)
	}

	rules, copies, opted, err := a.DisableActionsPlan(ctx)
	if err != nil || rules != 1 || copies != 1 || len(opted) != 0 {
		t.Fatalf("plan = %d rules, %d copies, opted %v, err %v", rules, copies, opted, err)
	}
	if f.dst.ActionsOff("mirrors", "one") {
		t.Fatal("the plan must not change anything")
	}

	res, err := a.DisableActionsAll(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if res.Rules != 1 || res.Copies != 1 || len(res.Failed) != 0 || len(res.Skipped) != 0 || res.Stopped {
		t.Fatalf("result = %+v", res)
	}
	if !f.dst.ActionsOff("mirrors", "one") {
		t.Fatal("Actions still on in the copy")
	}

	// Idempotent: a second sweep changes the same copy again and reports it.
	res, err = a.DisableActionsAll(ctx)
	if err != nil || res.Copies != 1 {
		t.Fatalf("second sweep = %+v, %v", res, err)
	}
}

// A mirror that opted in to keeping Actions is never touched.
func TestDisableActionsAllRespectsOptIn(t *testing.T) {
	f := newUIFixture(t)
	a := f.build(f.options())
	ctx := context.Background()
	addRuleOpt(t, a, "ui1", "mirrors/keep", boolPtr(false))
	k := seedPair(t, a, "ui1", "mirrors/keep")
	if err := f.dst.AddRepo(forge.Repo{Owner: "mirrors", Name: "keep", DefaultBranch: "main"}); err != nil {
		t.Fatal(err)
	}
	if err := a.Store.MarkOwned(ctx, k.DstForge, k.DstRepo, state.OwnedCreated); err != nil {
		t.Fatal(err)
	}

	rules, copies, opted, err := a.DisableActionsPlan(ctx)
	if err != nil || rules != 0 || copies != 0 || len(opted) != 1 || opted[0] != "ui1" {
		t.Fatalf("plan = %d rules, %d copies, opted %v, err %v", rules, copies, opted, err)
	}
	res, err := a.DisableActionsAll(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if res.Copies != 0 || len(res.OptedOut) != 1 || res.OptedOut[0] != "ui1" {
		t.Fatalf("result = %+v", res)
	}
	if f.dst.ActionsOff("mirrors", "keep") {
		t.Fatal("a mirror that opted in was changed")
	}
}

// Failures and destinations that are not gitmirror's are reported, not fatal.
func TestDisableActionsAllReportsProblems(t *testing.T) {
	f := newUIFixture(t)
	o := f.options()
	o.Providers["dst"] = failSettings{f.dst}
	a := f.build(o)
	ctx := context.Background()
	addRuleOpt(t, a, "ui1", "mirrors/one", nil)
	addRuleOpt(t, a, "ui2", "mirrors/manual", nil)
	k := seedPair(t, a, "ui1", "mirrors/one")
	if err := a.Store.MarkOwned(ctx, k.DstForge, k.DstRepo, state.OwnedCreated); err != nil {
		t.Fatal(err)
	}
	// ui2's pair is not owned by gitmirror.
	seedPair(t, a, "ui2", "mirrors/manual")

	res, err := a.DisableActionsAll(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if res.Copies != 0 || len(res.Failed) != 1 || !strings.Contains(res.Failed[0], "may not change") {
		t.Fatalf("result = %+v", res)
	}
	if len(res.Skipped) != 1 || !strings.Contains(res.Skipped[0], "not a copy gitmirror made") {
		t.Fatalf("skipped = %v", res.Skipped)
	}
}

// A destination whose site left the configuration is reported.
func TestDisableActionsAllReportsMissingSite(t *testing.T) {
	f := newUIFixture(t)
	o := f.options()
	delete(o.Providers, "dst")
	a := f.build(o)
	ctx := context.Background()
	addRuleOpt(t, a, "ui1", "mirrors/one", nil)
	k := seedPair(t, a, "ui1", "mirrors/one")
	if err := a.Store.MarkOwned(ctx, k.DstForge, k.DstRepo, state.OwnedCreated); err != nil {
		t.Fatal(err)
	}
	res, err := a.DisableActionsAll(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Failed) != 1 || !strings.Contains(res.Failed[0], "no longer configured") {
		t.Fatalf("result = %+v", res)
	}
}
