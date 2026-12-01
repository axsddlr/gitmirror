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

// noDeleter exposes only the forge.Provider method set: no DeleteRepo.
type noDeleter struct{ forge.Provider }

// addUIRule stores a rule added in the web UI, from src to dst.
func addUIRule(t *testing.T, a *App, name, dstRepo string) {
	t.Helper()
	err := a.UpdateUI(context.Background(), func(c *UIConfig) error {
		return c.PutRule(config.Rule{
			Name: name,
			From: config.Source{Forge: "src", Owner: "alice"},
			To:   config.Dest{Forge: "dst", Repo: dstRepo},
		})
	})
	if err != nil {
		t.Fatal(err)
	}
}

// seedPair records a pair of the rule, as a finished run would.
func seedPair(t *testing.T, a *App, rule, dstRepo string) state.PairKey {
	t.Helper()
	ctx := context.Background()
	k := state.PairKey{Rule: rule, SrcForge: "src", SrcRepo: "alice/x", DstForge: "dst", DstRepo: dstRepo}
	id, err := a.Store.StartRun(ctx, k, "cli")
	if err != nil {
		t.Fatal(err)
	}
	if err := a.Store.FinishRun(ctx, id, state.RunOK, nil, "", "", 1); err != nil {
		t.Fatal(err)
	}
	return k
}

// Deleting a mirror with removeCopies deletes the copies gitmirror owns.
func TestDeleteMirrorDeletesOwnedCopies(t *testing.T) {
	f := newUIFixture(t)
	a := f.build(f.options())
	ctx := context.Background()
	addUIRule(t, a, "ui1", "mirrors/one")
	k := seedPair(t, a, "ui1", "mirrors/one")
	if err := f.dst.AddRepo(forge.Repo{Owner: "mirrors", Name: "one", DefaultBranch: "main"}); err != nil {
		t.Fatal(err)
	}
	if err := a.Store.MarkOwned(ctx, k.DstForge, k.DstRepo, state.OwnedCreated); err != nil {
		t.Fatal(err)
	}

	res, err := a.DeleteMirror(ctx, "ui1", true)
	if err != nil {
		t.Fatal(err)
	}
	if res.Deleted != 1 || res.Kept != 0 || res.Missing != 0 || len(res.Failed) != 0 {
		t.Fatalf("result = %+v", res)
	}
	if _, err := f.dst.GetRepo(ctx, "mirrors", "one"); !errors.Is(err, forge.ErrNotFound) {
		t.Fatalf("copy still there: %v", err)
	}
	if _, owned, err := a.Store.OwnershipOf(ctx, k.DstForge, k.DstRepo); err != nil || owned {
		t.Fatalf("ownership left behind: %v %v", owned, err)
	}
	if a.Config().RuleOrigin("ui1") != "" {
		t.Fatal("mirror not deleted")
	}
}

// A destination gitmirror does not own is never deleted.
func TestDeleteMirrorLeavesUnownedCopies(t *testing.T) {
	f := newUIFixture(t)
	a := f.build(f.options())
	ctx := context.Background()
	addUIRule(t, a, "ui1", "mirrors/manual")
	seedPair(t, a, "ui1", "mirrors/manual")
	if err := f.dst.AddRepo(forge.Repo{Owner: "mirrors", Name: "manual", DefaultBranch: "main"}); err != nil {
		t.Fatal(err)
	}

	res, err := a.DeleteMirror(ctx, "ui1", true)
	if err != nil {
		t.Fatal(err)
	}
	if res.Kept != 1 || res.Deleted != 0 || len(res.Failed) != 0 {
		t.Fatalf("result = %+v", res)
	}
	if _, err := f.dst.GetRepo(ctx, "mirrors", "manual"); err != nil {
		t.Fatalf("unowned copy was touched: %v", err)
	}
	if a.Config().RuleOrigin("ui1") != "" {
		t.Fatal("mirror not deleted")
	}
}

// A site that cannot delete repositories is reported, not hidden, and the
// mirror is still removed.
func TestDeleteMirrorReportsUndeletableCopy(t *testing.T) {
	f := newUIFixture(t)
	o := f.options()
	o.Providers["dst"] = noDeleter{f.dst}
	a := f.build(o)
	ctx := context.Background()
	addUIRule(t, a, "ui1", "mirrors/one")
	k := seedPair(t, a, "ui1", "mirrors/one")
	if err := a.Store.MarkOwned(ctx, k.DstForge, k.DstRepo, state.OwnedCreated); err != nil {
		t.Fatal(err)
	}

	res, err := a.DeleteMirror(ctx, "ui1", true)
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Failed) != 1 || !strings.Contains(res.Failed[0], "cannot delete repositories") {
		t.Fatalf("result = %+v", res)
	}
	if a.Config().RuleOrigin("ui1") != "" {
		t.Fatal("mirror not deleted")
	}
}

// A destination whose site was removed from the configuration is reported.
func TestDeleteMirrorReportsMissingSite(t *testing.T) {
	f := newUIFixture(t)
	o := f.options()
	delete(o.Providers, "dst")
	a := f.build(o)
	ctx := context.Background()
	addUIRule(t, a, "ui1", "mirrors/one")
	k := seedPair(t, a, "ui1", "mirrors/one")
	if err := a.Store.MarkOwned(ctx, k.DstForge, k.DstRepo, state.OwnedCreated); err != nil {
		t.Fatal(err)
	}

	res, err := a.DeleteMirror(ctx, "ui1", true)
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Failed) != 1 || !strings.Contains(res.Failed[0], "no longer configured") {
		t.Fatalf("result = %+v", res)
	}
}

// A rule from the config file cannot be deleted in the web UI, so its copies
// must not be deleted either.
func TestDeleteMirrorRefusesFileRule(t *testing.T) {
	f := newUIFixture(t)
	a := f.build(f.options())
	ctx := context.Background()
	k := seedPair(t, a, "r1", "mirrors/keep")
	if err := f.dst.AddRepo(forge.Repo{Owner: "mirrors", Name: "keep", DefaultBranch: "main"}); err != nil {
		t.Fatal(err)
	}
	if err := a.Store.MarkOwned(ctx, k.DstForge, k.DstRepo, state.OwnedCreated); err != nil {
		t.Fatal(err)
	}
	if _, err := a.DeleteMirror(ctx, "r1", true); !errors.Is(err, config.ErrFileDefined) {
		t.Fatalf("err = %v, want ErrFileDefined", err)
	}
	if _, err := f.dst.GetRepo(ctx, "mirrors", "keep"); err != nil {
		t.Fatalf("copy of a config-file rule was deleted: %v", err)
	}

	if _, err := a.DeleteMirror(ctx, "nosuch", true); !errors.Is(err, ErrUnknownEntry) {
		t.Fatalf("unknown rule: err = %v", err)
	}
}
