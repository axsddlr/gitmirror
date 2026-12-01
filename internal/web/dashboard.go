package web

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"time"

	"gitmirror/internal/app"
	"gitmirror/internal/config"
	"gitmirror/internal/engine"
	"gitmirror/internal/state"
)

// pairView is one original -> copy pair of a mirror.
type pairView struct {
	ID                       string
	Src, SrcURL, Dst, DstURL string
	Status                   statusView
	Last, LastAbs            string
	Problem                  *problem
	// NeedsPrune marks the last run stopped by the mass ref deletion guard:
	// the copy was left untouched and a one-off allow-prune run can go ahead.
	NeedsPrune bool
	Progress   *progressView // set while a copy is running
}

// mirrorView is one mirror (rule) with the state of its pairs.
type mirrorView struct {
	Name           string
	FromFile       bool
	From, To       string
	Every          string
	Status         statusView
	LastRun        string
	LastRunAbs     string
	Pairs          []pairView
	Problems, OKs  int
	NotCopied, Run int
	Progress       *progressView // running copies of this mirror, averaged
}

// pairID encodes a pair key for a URL.
func pairID(k state.PairKey) string { return base64.RawURLEncoding.EncodeToString([]byte(k.String())) }

func parsePairID(id string) (state.PairKey, bool) {
	b, err := base64.RawURLEncoding.DecodeString(id)
	if err != nil {
		return state.PairKey{}, false
	}
	var parts []string
	if json.Unmarshal(b, &parts) != nil || len(parts) != 5 {
		return state.PairKey{}, false
	}
	return state.PairKey{Rule: parts[0], SrcForge: parts[1], SrcRepo: parts[2], DstForge: parts[3], DstRepo: parts[4]}, true
}

// repoURL is the web page of repo on site, when its address is known.
func repoURL(snap *app.Snapshot, site, repo string) string {
	base := snap.ForgeURLs[site]
	if !strings.HasPrefix(base, "https://") && !strings.HasPrefix(base, "http://") {
		return ""
	}
	return base + "/" + repo
}

// mirrorViews returns every mirror of the current configuration with the
// stored state of its pairs.
func (u *UI) mirrorViews(ctx context.Context) ([]mirrorView, error) {
	snap := u.App.Snapshot()
	cfg := snap.Config
	pairs, err := u.App.Store.Pairs(ctx)
	if err != nil {
		return nil, err
	}
	byRule := map[string][]state.PairState{}
	for _, p := range pairs {
		byRule[p.Key.Rule] = append(byRule[p.Key.Rule], p)
	}
	now := u.now()
	out := make([]mirrorView, 0, len(cfg.Rules))
	for _, r := range cfg.Rules {
		m := mirrorView{Name: r.Name, FromFile: cfg.RuleOrigin(r.Name) == config.OriginFile,
			From: fromLabel(r), To: toLabel(r), Every: everyLabel(r.Effective(cfg.Defaults).Interval), Status: stNever}
		if len(byRule[r.Name]) > 0 {
			m.Status = stOK
		}
		var lastRun time.Time
		for _, ps := range byRule[r.Name] {
			pv, run, err := u.pairView(ctx, snap, ps, now)
			if err != nil {
				return nil, err
			}
			m.Status = worse(m.Status, pv.Status)
			switch pv.Status {
			case stOK:
				m.OKs++
			case stNever:
				m.NotCopied++
			case stRunning:
				m.Run++
			default:
				m.Problems++
			}
			if run.Started.After(lastRun) {
				lastRun = run.Started
			}
			m.Pairs = append(m.Pairs, pv)
		}
		m.Progress = mirrorProgress(m.Pairs)
		m.LastRun, m.LastRunAbs = relTime(now, lastRun), absTime(lastRun)
		out = append(out, m)
	}
	return out, nil
}

// pairView describes one stored pair; run is its latest run (zero if none).
func (u *UI) pairView(ctx context.Context, snap *app.Snapshot, ps state.PairState, now time.Time) (pairView, state.Run, error) {
	k := ps.Key
	pv := pairView{ID: pairID(k), Src: k.SrcForge + ": " + k.SrcRepo, Dst: k.DstForge + ": " + k.DstRepo,
		SrcURL: repoURL(snap, k.SrcForge, k.SrcRepo), DstURL: repoURL(snap, k.DstForge, k.DstRepo), Status: stNever}
	runs, err := u.App.Store.Runs(ctx, k, 1)
	if err != nil {
		return pv, state.Run{}, err
	}
	var run state.Run
	if len(runs) > 0 {
		run = runs[0]
		pv.Status = runStatus(run)
		if run.Status == state.RunRunning {
			p := runProgress(run.Steps, ruleIncludes(snap, k.Rule, "lfs"))
			pv.Progress = &p
		}
		if run.Status != state.RunOK && run.Status != state.RunRunning && run.Error != "" {
			p := explain(run.Error)
			pv.Problem = &p
			pv.NeedsPrune = strings.Contains(run.Error, engine.MassDeletionMarker)
		}
	}
	pv.Last, pv.LastAbs = relTime(now, ps.LastSuccess), absTime(ps.LastSuccess)
	return pv, run, nil
}

type dashboardData struct {
	Sites, Mirrors int
	Pairs, OK      int
	Problems       int
	NotCopied      int
	Running        int
	List           []mirrorView
	CanSync        bool
}

func (u *UI) dashboard(w http.ResponseWriter, r *http.Request) {
	ms, err := u.mirrorViews(r.Context())
	if err != nil {
		u.serverError(w, r, err)
		return
	}
	d := dashboardData{Sites: len(u.App.Config().Forges), Mirrors: len(ms), List: ms, CanSync: u.SyncAll != nil}
	for _, m := range ms {
		d.Pairs += len(m.Pairs)
		d.OK += m.OKs
		d.Problems += m.Problems
		d.Running += m.Run
		d.NotCopied += m.NotCopied
		if len(m.Pairs) == 0 {
			d.NotCopied++
		}
	}
	u.render(w, r, "dashboard", View{Title: "Dashboard", Section: "dashboard", Data: d, Live: u.live(d.Running > 0)})
}

type runView struct {
	Started, StartedAbs string
	Trigger             string
	Status              statusView
	Problem             *problem
	Steps               []stepView
}

type stepView struct {
	// Plain is Detail in plain words; "" shows Detail as it is.
	Label, Plain, Detail string
	Status               statusView
}

type pairData struct {
	Mirror string
	Pair   pairView
	Runs   []runView
	// CanPrune offers the one-off allow-deletions run: the last copy stopped
	// at the guard and a daemon is there to run it.
	CanPrune bool
	// Back is the page to return to after starting that run.
	Back string
}

func triggerLabel(t string) string {
	switch t {
	case "schedule":
		return "On schedule or Sync now"
	case "webhook":
		return "Webhook"
	case "cli":
		return "Command line"
	}
	return t
}

func (u *UI) pairPage(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	k, ok := parsePairID(r.URL.Query().Get("k"))
	if !ok {
		u.notFound(w, r)
		return
	}
	ps, ok, err := u.App.Store.Pair(ctx, k)
	if err != nil {
		u.serverError(w, r, err)
		return
	}
	if !ok {
		u.notFound(w, r)
		return
	}
	now := u.now()
	pv, _, err := u.pairView(ctx, u.App.Snapshot(), ps, now)
	if err != nil {
		u.serverError(w, r, err)
		return
	}
	runs, err := u.App.Store.Runs(ctx, k, 20)
	if err != nil {
		u.serverError(w, r, err)
		return
	}
	d := pairData{Mirror: k.Rule, Pair: pv, Back: r.URL.RequestURI(),
		CanPrune: u.SyncNowAllowPrune != nil && pv.NeedsPrune}
	for _, run := range runs {
		rv := runView{Started: relTime(now, run.Started), StartedAbs: absTime(run.Started),
			Trigger: triggerLabel(run.Trigger), Status: runStatus(run)}
		if run.Error != "" && run.Status != state.RunOK {
			p := explain(run.Error)
			rv.Problem = &p
		}
		for _, s := range run.Steps {
			rv.Steps = append(rv.Steps, stepView{Label: stepLabel(s.Step), Plain: stepDetail(s.Step, s.Detail),
				Detail: s.Detail, Status: stepStatus(s.Status)})
		}
		d.Runs = append(d.Runs, rv)
	}
	u.render(w, r, "pair", View{Title: k.SrcRepo + " → " + k.DstRepo, Section: "dashboard", Data: d,
		Live: u.live(pv.Status == stRunning)})
}

// ---- mirrors list, delete, sync ----

type mirrorsData struct {
	List    []mirrorView
	Sites   int
	CanSync bool
}

func (u *UI) mirrorsPage(w http.ResponseWriter, r *http.Request) {
	ms, err := u.mirrorViews(r.Context())
	if err != nil {
		u.serverError(w, r, err)
		return
	}
	running := false
	for _, m := range ms {
		running = running || m.Run > 0
	}
	u.render(w, r, "mirrors", View{Title: "Mirrors", Section: "mirrors", Live: u.live(running),
		Data: mirrorsData{List: ms, Sites: len(u.App.Config().Forges), CanSync: u.SyncNow != nil}})
}

// mirrorCopies lists a mirror's destination repositories as the delete page
// shows them, with how many gitmirror owns (created or adopted: only those
// may be deleted) and how many it does not.
func (u *UI) mirrorCopies(ctx context.Context, name string) (owned, kept int, items []string, err error) {
	pairs, err := u.App.Store.Pairs(ctx)
	if err != nil {
		return 0, 0, nil, err
	}
	for _, ps := range pairs {
		if ps.Key.Rule != name {
			continue
		}
		dst := ps.Key.DstForge + ": " + ps.Key.DstRepo
		_, ok, err := u.App.Store.OwnershipOf(ctx, ps.Key.DstForge, ps.Key.DstRepo)
		if err != nil {
			return 0, 0, nil, err
		}
		if ok {
			owned++
			items = append(items, dst)
			continue
		}
		kept++
		items = append(items, dst+" (not created by gitmirror; it is left alone)")
	}
	return owned, kept, items, nil
}

func (u *UI) deleteMirrorPage(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("name")
	if !u.editableMirror(w, r, name) {
		return
	}
	owned, kept, items, err := u.mirrorCopies(r.Context(), name)
	if err != nil {
		u.serverError(w, r, err)
		return
	}
	d := confirmData{Items: items, Action: "/mirrors/" + name + "/delete", Button: "Delete mirror", Back: "/mirrors",
		Lines: []string{"The mirror stops updating the copies listed here."}}
	switch {
	case len(items) == 0:
		d.Lines = append(d.Lines, "No copies have been made yet, so there is nothing to delete on a site.")
	case owned == 0:
		d.Lines = append(d.Lines, "None of them was created by gitmirror, so deleting this mirror leaves them alone.")
	default:
		d.Lines = append(d.Lines, fmt.Sprintf(
			"gitmirror created or adopted %d of them. Tick the box to delete those on their sites as well; that cannot be undone.", owned))
		d.Check = &confirmCheck{Name: "copies",
			Label: fmt.Sprintf("Also delete the %d copies gitmirror created or adopted", owned)}
		if kept > 0 {
			d.Lines = append(d.Lines, fmt.Sprintf(
				"The other %d were not created by gitmirror and are always left alone.", kept))
		}
	}
	u.render(w, r, "confirm", View{Title: "Delete mirror " + name, Section: "mirrors", Data: d})
}

func (u *UI) deleteMirror(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("name")
	if !u.editableMirror(w, r, name) {
		return
	}
	// The confirm page's inline checkbox: also delete the copies gitmirror
	// owns on their sites.
	removeCopies := r.PostFormValue("copies") == "1"
	res, err := u.App.DeleteMirror(r.Context(), name, removeCopies)
	switch {
	case errors.Is(err, config.ErrFileDefined):
		u.fileDefined(w, r, "The mirror "+name)
		return
	case errors.Is(err, app.ErrUnknownEntry):
		u.notFound(w, r)
		return
	case err != nil:
		u.serverError(w, r, err)
		return
	}
	for _, f := range res.Failed {
		u.log().Warn("web UI: copy not deleted", "mirror", name, "err", f)
	}
	u.log().Info("web UI: mirror deleted", "mirror", name, "copies_deleted", res.Deleted,
		"copies_missing", res.Missing, "copies_kept", res.Kept, "copies_failed", len(res.Failed))
	msg := "Mirror " + name + " deleted."
	flash := FlashSuccess
	switch {
	case !removeCopies:
		msg += " The copies already made are kept."
	default:
		switch {
		case res.Deleted > 0:
			msg += fmt.Sprintf(" %d copies were deleted.", res.Deleted)
		case res.Missing > 0:
			msg += " The copies were already gone."
		case res.Kept > 0:
			msg += " No copies were deleted."
		case len(res.Failed) > 0:
			msg += " No copies could be deleted."
		default:
			msg += " It had no copies yet."
		}
		if res.Kept > 0 {
			msg += fmt.Sprintf(" %d copies gitmirror did not create were left alone.", res.Kept)
		}
		if n := len(res.Failed); n > 0 {
			msg += fmt.Sprintf(" %d copies could not be deleted; see the gitmirror log.", n)
			flash = FlashError
		}
	}
	u.setFlash(w, r, flash, msg)
	redirect(w, r, "/mirrors")
}

// back returns the form's "back" path when it is a local page, else def.
func back(r *http.Request, def string) string {
	if b := r.PostFormValue("back"); b != "" && safeNext(b) == b {
		return b
	}
	return def
}

func (u *UI) syncMirror(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("name")
	if u.App.Config().RuleOrigin(name) == "" {
		u.notFound(w, r)
		return
	}
	// The pair page's explicit "allow the deletions" action: that run may
	// delete destination refs beyond the guard, like `sync --allow-prune`.
	if r.PostFormValue("allow_prune") == "1" {
		if u.SyncNowAllowPrune == nil {
			u.notFound(w, r)
			return
		}
		if err := u.SyncNowAllowPrune(name); err != nil {
			u.log().Warn("web UI: sync now (allow prune)", "mirror", name, "err", err)
			u.setFlash(w, r, FlashError, "gitmirror could not start copying "+name+". See the gitmirror log.")
		} else {
			u.markSyncAsked()
			u.setFlash(w, r, FlashInfo, "Copying "+name+" now, allowed to delete the branches and tags the original no longer has. This page updates by itself until it is done.")
		}
		redirect(w, r, back(r, "/mirrors"))
		return
	}
	if u.SyncNow == nil {
		u.notFound(w, r)
		return
	}
	if err := u.SyncNow(name); err != nil {
		u.log().Warn("web UI: sync now", "mirror", name, "err", err)
		u.setFlash(w, r, FlashError, "gitmirror could not start copying "+name+". See the gitmirror log.")
	} else {
		u.markSyncAsked()
		u.setFlash(w, r, FlashInfo, "Copying "+name+" now. This page updates by itself until it is done.")
	}
	redirect(w, r, back(r, "/mirrors"))
}

func (u *UI) syncAll(w http.ResponseWriter, r *http.Request) {
	if u.SyncAll == nil {
		u.notFound(w, r)
		return
	}
	if err := u.SyncAll(); err != nil {
		u.log().Warn("web UI: sync all", "err", err)
		u.setFlash(w, r, FlashError, "gitmirror could not start copying. See the gitmirror log.")
	} else {
		u.markSyncAsked()
		u.setFlash(w, r, FlashInfo, "Copying every mirror now. This page updates by itself until they are done.")
	}
	redirect(w, r, back(r, "/"))
}

// sortedNames returns the keys of m, sorted.
func sortedNames[V any](m map[string]V) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	slices.Sort(out)
	return out
}

// ---- mass Actions-off action ----

// turnActionsOffPage confirms the sweep that turns Actions off in the copies
// of every mirror whose policy says so, without waiting for their next run.
func (u *UI) turnActionsOffPage(w http.ResponseWriter, r *http.Request) {
	rules, copies, optedOut, err := u.App.DisableActionsPlan(r.Context())
	if err != nil {
		u.serverError(w, r, err)
		return
	}
	d := confirmData{Back: "/mirrors", ButtonClass: "btn-primary"}
	if rules == 0 {
		d.Lines = []string{"Every mirror either keeps Actions enabled or has no copies yet, so there is nothing to turn off."}
	} else {
		d.Action = "/mirrors/turn-actions-off"
		d.Button = "Turn Actions off"
		d.Lines = []string{
			fmt.Sprintf("This turns Actions off in %d copies across %d mirrors now, without copying anything.", copies, rules),
			"The workflow files stay in the copies; only the repository's Actions setting changes, and copies whose site refuses the change are reported while the others still run.",
		}
	}
	if len(optedOut) > 0 {
		d.Lines = append(d.Lines, "These mirrors keep Actions enabled because they opted in: "+strings.Join(optedOut, ", ")+".")
	}
	u.render(w, r, "confirm", View{Title: "Turn Actions off in all copies", Section: "mirrors", Data: d})
}

func (u *UI) turnActionsOff(w http.ResponseWriter, r *http.Request) {
	// The UI server allows 60s per response; stop before that and report.
	ctx, cancel := context.WithTimeout(r.Context(), 50*time.Second)
	defer cancel()
	res, err := u.App.DisableActionsAll(ctx)
	if err != nil {
		u.serverError(w, r, err)
		return
	}
	for _, f := range res.Failed {
		u.log().Warn("web UI: Actions not turned off", "err", f)
	}
	for _, s := range res.Skipped {
		u.log().Info("web UI: copy left alone", "why", s)
	}
	u.log().Info("web UI: Actions turned off in copies", "rules", res.Rules, "copies", res.Copies,
		"opted_out", len(res.OptedOut), "failed", len(res.Failed), "skipped", len(res.Skipped), "stopped", res.Stopped)
	msg := fmt.Sprintf("Actions are off in %d copies of %d mirrors.", res.Copies, res.Rules)
	flash := FlashSuccess
	if len(res.OptedOut) > 0 {
		msg += fmt.Sprintf(" %d mirrors keep Actions enabled because they opted in.", len(res.OptedOut))
	}
	if len(res.Skipped) > 0 {
		msg += fmt.Sprintf(" %d copies were left alone.", len(res.Skipped))
	}
	if n := len(res.Failed); n > 0 {
		msg += fmt.Sprintf(" %d copies could not be changed; see the gitmirror log.", n)
		flash = FlashError
	}
	if res.Stopped {
		msg += " The time ran out before every copy was done; run it again to finish."
		flash = FlashInfo
	}
	u.setFlash(w, r, flash, msg)
	redirect(w, r, "/mirrors")
}
