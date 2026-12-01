package web

import (
	"net/http"
	"net/url"
	"strings"
	"testing"
)

// Actions are off in the copy by default; the wizard's "keep Actions enabled"
// checkbox is the opt-in, saved with the rule and filled back in on editing.
func TestWizardKeepActions(t *testing.T) {
	w := newWorld(t, "")
	w.addSites()
	w.addRepo(w.gh.Provider, "alice", "one")
	c := w.admin()
	base := url.Values{"step": {"options"}, "src": {"github"}, "mode": {"pick"}, "account": {"alice"}, "repo": {"one"},
		"dst": {"git-example-com"}, "dstowner": {"carol"}, "naming": {"same"}, "visibility": {"private"}, "interval": {"1h"},
		"feat": {"releases"}, "name": {"noacts"}, "optsset": {"1"}}

	// The options step itself offers the opt-in (navigated to from Copy to).
	to := maps(base)
	to.Set("step", "to")
	opts := c.postForm("/mirrors/new", "/mirrors/wizard", withGo(to, "next"))
	mustContain(t, opts, `name="keepactions"`, "Keep Actions enabled in the copy")

	// The default is Actions off in the copy, and nothing is saved to opt in.
	preview := c.postForm("/mirrors/new", "/mirrors/wizard", withGo(base, "preview"))
	mustContain(t, preview, "Turned off in the copy")
	if r := c.postForm("/mirrors/new", "/mirrors/wizard", withGo(base, "save")); r.code != http.StatusSeeOther {
		t.Fatalf("save = %d\n%.3000s", r.code, r.body)
	}
	if got := uiRule(t, w, "noacts"); got.DisableActions != nil {
		t.Fatalf("saved an override without opting in: %+v", got.DisableActions)
	}
	// Editing shows the checkbox unticked (the default).
	if h := hidden(c.get("/mirrors/noacts/edit").body); h.Get("keepactions") != "" {
		t.Fatalf("edit prefill keepactions = %q", h.Get("keepactions"))
	}

	// Tick it: the rule opts in, the summary says so and editing keeps it.
	on := maps(base)
	on.Set("keepactions", "1")
	on.Set("name", "acts")
	on.Set("dstowner", "dave")
	preview = c.postForm("/mirrors/new", "/mirrors/wizard", withGo(on, "preview"))
	if strings.Contains(preview.body, "Turned off in the copy") {
		t.Fatalf("summary still says Actions are off:\n%.2000s", preview.body)
	}
	if r := c.postForm("/mirrors/new", "/mirrors/wizard", withGo(on, "save")); r.code != http.StatusSeeOther {
		t.Fatalf("save with Actions = %d\n%.3000s", r.code, r.body)
	}
	got := uiRule(t, w, "acts")
	if got.DisableActions == nil || *got.DisableActions {
		t.Fatalf("saved disable_actions = %v, want an explicit opt-in", got.DisableActions)
	}
	if h := hidden(c.get("/mirrors/acts/edit").body); h.Get("keepactions") != "1" {
		t.Fatalf("edit prefill keepactions = %q", h.Get("keepactions"))
	}
}
