package web

import (
	"context"
	"errors"
	"net/http"
	"net/url"
	"strings"
	"testing"

	"gitmirror/internal/config"
	"gitmirror/internal/forge"
	"gitmirror/internal/state"
)

// Deleting a mirror with the inline "also delete the copies" box removes the
// copies gitmirror created.
func TestDeleteMirrorDeletesCopies(t *testing.T) {
	w := newWorld(t, "")
	w.addSites()
	w.addRepo(w.gh.Provider, "alice", "one")
	w.putRule(config.Rule{Name: "m1", From: config.Source{Forge: "github", Repo: "alice/one"},
		To: config.Dest{Forge: "git-example-com", Repo: "carol/one"}})
	if _, err := w.app.Sync(context.Background(), []string{"m1"}, nil, false, "cli"); err != nil {
		t.Fatal(err)
	}
	if _, err := w.gt.GetRepo(context.Background(), "carol", "one"); err != nil {
		t.Fatalf("the copy was not created: %v", err)
	}
	c := w.admin()
	r := c.postForm("/mirrors/m1/delete", "/mirrors/m1/delete", url.Values{"copies": {"1"}})
	if r.code != http.StatusSeeOther {
		t.Fatalf("delete with copies = %d\n%.2000s", r.code, r.body)
	}
	if w.app.Config().RuleOrigin("m1") != "" {
		t.Fatal("mirror not deleted")
	}
	if _, err := w.gt.GetRepo(context.Background(), "carol", "one"); !errors.Is(err, forge.ErrNotFound) {
		t.Fatalf("copy still there: %v", err)
	}
	mustContain(t, c.get("/mirrors"), "Mirror m1 deleted. 1 copies were deleted.")
}

// A destination gitmirror does not own is left alone, and the page says so.
func TestDeleteMirrorLeavesUnownedCopies(t *testing.T) {
	w := newWorld(t, "")
	w.addSites()
	if err := w.gt.AddRepo(forge.Repo{Owner: "carol", Name: "manual", DefaultBranch: "main"}); err != nil {
		t.Fatal(err)
	}
	w.putRule(config.Rule{Name: "m1", From: config.Source{Forge: "github", Repo: "alice/one"},
		To: config.Dest{Forge: "git-example-com", Repo: "carol/manual"}})
	k := state.PairKey{Rule: "m1", SrcForge: "github", SrcRepo: "alice/one", DstForge: "git-example-com", DstRepo: "carol/manual"}
	id, err := w.app.Store.StartRun(context.Background(), k, "cli")
	if err != nil {
		t.Fatal(err)
	}
	if err := w.app.Store.FinishRun(context.Background(), id, state.RunOK, nil, "", "", 1); err != nil {
		t.Fatal(err)
	}
	c := w.admin()
	page := c.get("/mirrors/m1/delete")
	mustContain(t, page, "carol/manual (not created by gitmirror; it is left alone)",
		"None of them was created by gitmirror")
	if strings.Contains(page.body, `name="copies"`) {
		t.Fatalf("unowned copies are offered for deletion:\n%.2000s", page.body)
	}
	if r := c.postForm("/mirrors/m1/delete", "/mirrors/m1/delete", url.Values{"copies": {"1"}}); r.code != http.StatusSeeOther {
		t.Fatalf("delete = %d", r.code)
	}
	if _, err := w.gt.GetRepo(context.Background(), "carol", "manual"); err != nil {
		t.Fatalf("unowned copy was touched: %v", err)
	}
	mustContain(t, c.get("/mirrors"), "1 copies gitmirror did not create were left alone.")
}
