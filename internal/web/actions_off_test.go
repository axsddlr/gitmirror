package web

import (
	"context"
	"net/http"
	"strings"
	"testing"

	"gitmirror/internal/config"
	"gitmirror/internal/forge"
	"gitmirror/internal/state"
)

// seedCopy records a mirror's pair and, when owned, gitmirror's ownership of
// the destination repository.
func seedCopy(t *testing.T, w *world, rule, dstRepo string, owned bool) {
	t.Helper()
	ctx := context.Background()
	k := state.PairKey{Rule: rule, SrcForge: "github", SrcRepo: "alice/x", DstForge: "git-example-com", DstRepo: dstRepo}
	id, err := w.app.Store.StartRun(ctx, k, "cli")
	if err != nil {
		t.Fatal(err)
	}
	if err := w.app.Store.FinishRun(ctx, id, state.RunOK, nil, "", "", 1); err != nil {
		t.Fatal(err)
	}
	if owned {
		if err := w.app.Store.MarkOwned(ctx, k.DstForge, k.DstRepo, state.OwnedCreated); err != nil {
			t.Fatal(err)
		}
	}
}

// The mass action turns Actions off in the copies of every mirror whose policy
// says so and leaves the mirrors that opted in alone.
func TestTurnActionsOffInAllCopies(t *testing.T) {
	w := newWorld(t, "")
	w.addSites()
	off := false
	w.putRule(config.Rule{Name: "m1", From: config.Source{Forge: "github", Owner: "alice"},
		To: config.Dest{Forge: "git-example-com", Owner: "carol"}})
	w.putRule(config.Rule{Name: "m2", From: config.Source{Forge: "github", Owner: "alice"},
		To: config.Dest{Forge: "git-example-com", Owner: "carol"}, DisableActions: &off})
	for _, name := range []string{"one", "keep"} {
		if err := w.gt.AddRepo(forge.Repo{Owner: "carol", Name: name, DefaultBranch: "main"}); err != nil {
			t.Fatal(err)
		}
	}
	seedCopy(t, w, "m1", "carol/one", true)
	seedCopy(t, w, "m2", "carol/keep", true)

	c := w.admin()
	mustContain(t, c.get("/mirrors"), "/mirrors/turn-actions-off", "Turn Actions off in all copies")

	// The confirmation says what it would do and names the opted-in mirror.
	page := c.get("/mirrors/turn-actions-off")
	mustContain(t, page, "1 copies across 1 mirrors", "m2", "opted in")

	r := c.postForm("/mirrors/turn-actions-off", "/mirrors/turn-actions-off", nil)
	if r.code != http.StatusSeeOther {
		t.Fatalf("turn Actions off = %d\n%.2000s", r.code, r.body)
	}
	if !w.gt.ActionsOff("carol", "one") {
		t.Fatal("Actions still on in the copy")
	}
	if w.gt.ActionsOff("carol", "keep") {
		t.Fatal("the mirror that opted in was changed")
	}
	mustContain(t, c.get("/mirrors"), "Actions are off in 1 copies of 1 mirrors.")
}

// With nothing to do the page says so and there is no button.
func TestTurnActionsOffNothingToDo(t *testing.T) {
	w := newWorld(t, "")
	w.addSites()
	c := w.admin()
	page := c.get("/mirrors/turn-actions-off")
	mustContain(t, page, "nothing to turn off")
	if strings.Contains(page.body, `action="/mirrors/turn-actions-off"`) {
		t.Fatalf("page offers the action with no copies:\n%.2000s", page.body)
	}
}
