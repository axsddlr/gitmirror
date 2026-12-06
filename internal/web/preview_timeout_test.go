package web

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"gitmirror/internal/app"
)

// TestPreviewTimeoutLandsOnOptions checks that a preview which gave up because
// a site did not answer is shown as a plain message on the options step (with
// every field still filled in) instead of leaving the browser waiting for a
// page that never arrives.
func TestPreviewTimeoutLandsOnOptions(t *testing.T) {
	h := newHarness(t)
	h.admin()
	req := httptest.NewRequest(http.MethodPost, "/mirrors/wizard", nil)
	rec := httptest.NewRecorder()
	f := &Form{Values: url.Values{"name": {"larp-copy"}}, Errors: map[string]string{}}
	wz := &wizard{
		Name: "larp-copy", Src: "src", Mode: modePick, Account: "carol", Dst: "dst",
		DstOwner: "carolm", Naming: namingSame, Visibility: "private", Interval: "1h", OptsSet: true,
		Picked: []string{"c1"}, Features: []string{"git"},
	}
	h.ui.changeFailed(rec, req, f, wz, fmt.Errorf("%w (%s)", app.ErrPreviewTimeout, "30s"))
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200\n%.2000s", rec.Code, rec.Body.String())
	}
	body := rec.Body.String()
	for _, want := range []string{
		"The check did not finish in time",
		"Nothing was saved",
		"Step 4 of 5",
		`value="larp-copy"`, // the form keeps what was typed
	} {
		if !strings.Contains(body, want) {
			t.Errorf("page is missing %q:\n%.4000s", want, body)
		}
	}
	if strings.Contains(body, "Step 5 of 5") {
		t.Error("page landed on the preview step")
	}
}
