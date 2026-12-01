package web

import (
	"context"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"testing"

	"gitmirror/internal/config"
	"gitmirror/internal/state"
)

// failedPair stores one failed run of rule m1's pair and returns the key.
func failedPair(t *testing.T, w *world, errMsg string) state.PairKey {
	t.Helper()
	ctx := context.Background()
	k := state.PairKey{Rule: "m1", SrcForge: "github", SrcRepo: "alice/a", DstForge: "git-example-com", DstRepo: "carol/a"}
	id, err := w.app.Store.StartRun(ctx, k, "schedule")
	if err != nil {
		t.Fatal(err)
	}
	if err := w.app.Store.FinishRun(ctx, id, state.RunFailed, nil, errMsg, "", 8); err != nil {
		t.Fatal(err)
	}
	return k
}

// The mass ref deletion guard leaves the copy untouched. The pair page offers
// a one-off allow-deletions run instead of pointing at the command line.
func TestAllowDeletionsFromPairPage(t *testing.T) {
	w := newWorld(t, "")
	w.addSites()
	w.putRule(config.Rule{Name: "m1", From: config.Source{Forge: "github", Owner: "alice"},
		To: config.Dest{Forge: "git-example-com", Owner: "carol"}})
	c := w.admin()
	k := failedPair(t, w, "sync would delete 6 of 8 destination refs (guard: more than 5 refs and more than 50%); "+
		"refusing to push. If the source really dropped them, allow it once")
	page := "/pair?k=" + pairID(k)

	mustContain(t, c.get(page), "Allow the deletions", `name="allow_prune"`, `action="/mirrors/m1/sync"`,
		"I removed those branches and tags from the original on purpose")

	// The button runs the one-off allow-prune sync, not the plain one.
	r := c.postForm(page, "/mirrors/m1/sync", url.Values{"allow_prune": {"1"}, "back": {page}})
	if r.code != http.StatusSeeOther {
		t.Fatalf("allow deletions = %d\n%.2000s", r.code, r.body)
	}
	if got := w.syncedPrune(); !slices.Equal(got, []string{"m1"}) {
		t.Fatalf("allow-prune calls = %v", got)
	}
	if got := w.synced(); len(got) != 0 {
		t.Fatalf("plain sync calls = %v", got)
	}

	// The ordinary Sync now button keeps its behaviour.
	if r := c.postForm(page, "/mirrors/m1/sync", url.Values{"back": {page}}); r.code != http.StatusSeeOther {
		t.Fatalf("sync now = %d", r.code)
	}
	if got := w.synced(); !slices.Equal(got, []string{"m1"}) {
		t.Fatalf("plain sync calls = %v", got)
	}
	if got := w.syncedPrune(); len(got) != 1 {
		t.Fatalf("allow-prune calls changed: %v", got)
	}
}

// Any other failure must not offer to delete refs.
func TestNoDeletionActionForOtherFailures(t *testing.T) {
	w := newWorld(t, "")
	w.addSites()
	w.putRule(config.Rule{Name: "m1", From: config.Source{Forge: "github", Owner: "alice"},
		To: config.Dest{Forge: "git-example-com", Owner: "carol"}})
	c := w.admin()
	k := failedPair(t, w, "git fetch: authentication failed")
	body := c.get("/pair?k=" + pairID(k)).body
	if strings.Contains(body, "Allow the deletions") || strings.Contains(body, `name="allow_prune"`) {
		t.Fatalf("other failure offers the deletion action:\n%.2000s", body)
	}
}

// Without a daemon there is nothing to queue, so the action is hidden.
func TestDeletionActionNeedsDaemon(t *testing.T) {
	w := newWorld(t, "")
	w.addSites()
	w.putRule(config.Rule{Name: "m1", From: config.Source{Forge: "github", Owner: "alice"},
		To: config.Dest{Forge: "git-example-com", Owner: "carol"}})
	k := failedPair(t, w, "refusing to push")
	w.configure = func(u *UI) {} // a daemon-less UI: no sync hooks
	w.restart()
	c := w.admin()
	if body := c.get("/pair?k=" + pairID(k)).body; strings.Contains(body, "Allow the deletions") {
		t.Fatalf("deletion action shown without a daemon:\n%.2000s", body)
	}
}
