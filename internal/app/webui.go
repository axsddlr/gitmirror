package app

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"
	"time"

	"gitmirror/internal/config"
	"gitmirror/internal/engine"
	"gitmirror/internal/forge"
	"gitmirror/internal/resolve"
	"gitmirror/internal/state"
)

// Settings keys of the server settings managed in the web UI. Each one is
// used only while the config file leaves the matching server field unset.
const (
	// SettingExternalURL is the public address (server.external_url).
	SettingExternalURL = "ui_external_url"
	// SettingWebhookSecret is the sealed webhook secret
	// (server.webhook_secret).
	SettingWebhookSecret = "ui_webhook_secret"
)

// checkTimeout bounds CheckForge.
const checkTimeout = 30 * time.Second

// previewTimeout bounds Preview from start to finish: resolving the rule (and
// the rules that share its destination), planning the pairs and returning the
// result. It leaves headroom under the web UI's 60s write timeout, so a forge
// that stops answering can never leave the browser waiting for a page that
// never arrives. It is a variable so tests can shorten it.
var previewTimeout = 45 * time.Second

// previewResolveTimeout is the part of previewTimeout that resolving the
// rules may use. A forge that does not answer must not consume the time the
// plan needs.
var previewResolveTimeout = 30 * time.Second

// ErrPreviewTimeout is returned by Preview when a forge did not answer in
// time. Nothing was saved; the web UI shows it as a plain message on the
// options step.
var ErrPreviewTimeout = errors.New("a site did not answer in time")

// PreviewLimit is the most pairs Preview plans; the rest are only counted
// (len(Resolve.Pairs) - len(Reports)).
const PreviewLimit = 200

// CheckForge builds a provider for forge f (as it would be named name) and
// asks it which account its token authenticates as, without saving
// anything. A forge without a token is a public, read-only site, so there is
// no account to report: it is checked with one unauthenticated request
// instead. Errors come from the provider and never contain the token.
func (a *App) CheckForge(ctx context.Context, name string, f config.Forge) (login string, err error) {
	cfg := &config.Config{Forges: map[string]config.Forge{name: f}}
	provs, err := BuildProviders(cfg, a.opts)
	if err != nil {
		return "", err
	}
	p, ok := provs[name]
	if !ok {
		return "", fmt.Errorf("forge %q: no provider", name)
	}
	ctx, cancel := context.WithTimeout(ctx, checkTimeout)
	defer cancel()
	if f.ReadOnly() {
		pr, ok := p.(forge.Probe)
		if !ok {
			return "", fmt.Errorf("forge %q cannot be checked without a token: %w", name, forge.ErrUnsupported)
		}
		return "", pr.Probe(ctx)
	}
	id, ok := p.(forge.Identity)
	if !ok {
		return "", fmt.Errorf("forge %q cannot report its account: %w", name, forge.ErrUnsupported)
	}
	return id.Login(ctx)
}

// Preview shows what saving a web UI change would do to one rule: it
// applies fn to a copy of the UI set, merges and validates it exactly like
// UpdateUI (errors match ErrConfig) and builds its providers, then resolves
// the rule and plans its pairs with the engine (engine.Options.PlanOnly).
// Nothing is persisted and the current snapshot stays: the plan reads the
// forges' APIs and the state store only, fetches no git data, leaves the
// git cache alone and never waits for a running sync. It plans at most
// PreviewLimit pairs (Reports) and is bounded end to end by previewTimeout,
// so it always answers: resolving the rules may use previewResolveTimeout of
// that, and a forge that does not answer within it stops the preview with
// ErrPreviewTimeout instead of leaving the request hanging.
//
// The rules sharing the rule's destination forge (and those that could
// mirror back into its source) are resolved too, so a destination another
// rule already writes to shows up as a dropped pair with a RuleError.
// Only rule's pairs, drops and errors are returned. An unknown rule wraps
// ErrNoMatch.
func (a *App) Preview(ctx context.Context, fn func(*UIConfig) error, rule string) (*SyncResult, error) {
	ctx, cancel := context.WithTimeout(ctx, previewTimeout)
	defer cancel()
	eff, provs, err := a.candidate(ctx, fn)
	if err != nil {
		if errors.Is(ctx.Err(), context.DeadlineExceeded) {
			return nil, fmt.Errorf("%w (%s)", ErrPreviewTimeout, previewTimeout)
		}
		return nil, err
	}
	var cand *config.Rule
	for i := range eff.Rules {
		if eff.Rules[i].Name == rule {
			cand = &eff.Rules[i]
		}
	}
	if cand == nil {
		return nil, fmt.Errorf("%w: unknown rule %q", ErrNoMatch, rule)
	}
	var related []string
	for _, r := range eff.Rules {
		if r.Name == rule || r.To.Forge == cand.To.Forge || r.From.Forge == cand.To.Forge && r.To.Forge == cand.From.Forge {
			related = append(related, r.Name)
		}
	}
	rctx, rcancel := context.WithTimeout(ctx, previewResolveTimeout)
	all := resolve.Resolve(rctx, eff, provs, related...)
	stalled := errors.Is(rctx.Err(), context.DeadlineExceeded)
	rcancel()
	res := resolve.Result{Complete: map[string]bool{rule: all.Complete[rule]}}
	for _, p := range all.Pairs {
		if p.Rule == rule {
			res.Pairs = append(res.Pairs, p)
		}
	}
	for _, p := range all.Dropped {
		if p.Rule == rule {
			res.Dropped = append(res.Dropped, p)
		}
	}
	for _, e := range all.Errors {
		if e.Rule == rule {
			res.Errors = append(res.Errors, e)
		}
	}
	if stalled && !all.Complete[rule] {
		// The rule could not be resolved at all, so there is nothing to
		// show. Another rule sharing the destination may be the one that
		// stopped answering; saying so would need per-rule timing.
		return nil, fmt.Errorf("%w (%s)", ErrPreviewTimeout, previewResolveTimeout)
	}
	plan := res.Pairs[:min(len(res.Pairs), PreviewLimit)]
	reports := a.Engine.Run(ctx, plan, engine.Options{DryRun: true, PlanOnly: true, Trigger: "preview",
		Providers: provs, ForgeURLs: ForgeURLs(eff)})
	if errors.Is(ctx.Err(), context.DeadlineExceeded) {
		return nil, fmt.Errorf("%w (%s)", ErrPreviewTimeout, previewTimeout)
	}
	return &SyncResult{Resolve: res, Reports: reports}, nil
}

// candidate applies fn to a copy of the UI set and returns the merged,
// validated config and its providers without installing or saving them.
func (a *App) candidate(ctx context.Context, fn func(*UIConfig) error) (*config.Config, map[string]forge.Provider, error) {
	a.updMu.Lock()
	defer a.updMu.Unlock()
	cur, err := a.loadUI(ctx)
	if err != nil {
		return nil, nil, err
	}
	next := cur.clone()
	if err := fn(next); err != nil {
		return nil, nil, err
	}
	if err := checkRuleKeys(next); err != nil {
		return nil, nil, err
	}
	eff, provs, err := a.effective(next)
	if err != nil {
		return nil, nil, err
	}
	if a.opts.Redact != nil {
		for _, f := range eff.Forges {
			a.opts.Redact(f.Token)
		}
	}
	return eff, provs, nil
}

func checkRuleKeys(u *UIConfig) error {
	for name, r := range u.Rules {
		if r.Name != name {
			return fmt.Errorf("rule stored under key %q is named %q", name, r.Name)
		}
	}
	return nil
}

// PublicAddress returns the effective server.external_url and whether the
// config file sets it (then the web UI cannot change it).
func (a *App) PublicAddress() (url string, fromFile bool) {
	return a.Config().Server.ExternalURL, a.file.Server.ExternalURL != ""
}

// WebhookSecret returns the effective webhook secret ("" when webhooks are
// not configured) and whether the config file sets it.
func (a *App) WebhookSecret() (secret string, fromFile bool) {
	return a.Config().Server.WebhookSecret, a.file.Server.WebhookSecret != ""
}

// SetPublicAddress stores the public address used when the config file has
// no server.external_url; "" removes it. The value is trimmed of spaces and
// trailing slashes and validated like external_url (errors match
// ErrConfig). It applies at once, like UpdateUI. With external_url in the
// config file it fails with an error wrapping config.ErrFileDefined.
func (a *App) SetPublicAddress(ctx context.Context, raw string) error {
	if a.file.Server.ExternalURL != "" {
		return fmt.Errorf("server.external_url is %w", config.ErrFileDefined)
	}
	v := strings.TrimRight(strings.TrimSpace(raw), "/")
	if v != "" {
		if err := config.ValidateExternalURL(v); err != nil {
			return configError{err}
		}
	}
	return a.updateServerSettings(ctx, func(u *UIConfig) (func() error, error) {
		if u.externalURL == v {
			return nil, nil
		}
		u.externalURL = v
		return func() error {
			if v == "" {
				return a.Store.DeleteSetting(ctx, SettingExternalURL)
			}
			return a.Store.PutSetting(ctx, SettingExternalURL, []byte(v))
		}, nil
	})
}

// EnsureWebhookSecret creates a random webhook secret, stored sealed, when
// neither the config file nor the web UI has one, and reports whether it
// did. The new secret applies at once (the webhook receiver uses it).
func (a *App) EnsureWebhookSecret(ctx context.Context) (created bool, err error) {
	if a.file.Server.WebhookSecret != "" {
		return false, nil
	}
	err = a.updateServerSettings(ctx, func(u *UIConfig) (func() error, error) {
		if u.webhookSecret != "" {
			return nil, nil
		}
		created = true
		return a.replaceSecret(ctx, u)
	})
	return created, err
}

// NewWebhookSecret replaces the web UI's webhook secret with a new random
// one; webhooks set up with the old secret stop being accepted. With a
// secret in the config file it fails with an error wrapping
// config.ErrFileDefined.
func (a *App) NewWebhookSecret(ctx context.Context) error {
	if a.file.Server.WebhookSecret != "" {
		return fmt.Errorf("server.webhook_secret is %w", config.ErrFileDefined)
	}
	return a.updateServerSettings(ctx, func(u *UIConfig) (func() error, error) {
		return a.replaceSecret(ctx, u)
	})
}

func (a *App) replaceSecret(ctx context.Context, u *UIConfig) (func() error, error) {
	b := make([]byte, 32)
	if _, err := rand.Read(b); err != nil {
		return nil, err
	}
	sec := hex.EncodeToString(b)
	box, err := a.secretBox(true)
	if err != nil {
		return nil, err
	}
	sealed, err := box.Seal([]byte(sec))
	if err != nil {
		return nil, fmt.Errorf("seal webhook secret: %w", err)
	}
	u.webhookSecret = sec
	return func() error { return a.Store.PutSetting(ctx, SettingWebhookSecret, sealed) }, nil
}

// updateServerSettings is UpdateUI for the server settings: fn changes a
// copy of the UI set and returns the store write (nil for no change); the
// result is validated and its providers built before the write, then the
// new snapshot is installed.
func (a *App) updateServerSettings(ctx context.Context, fn func(*UIConfig) (func() error, error)) error {
	if a.readOnly {
		return ErrReadOnly
	}
	a.updMu.Lock()
	defer a.updMu.Unlock()
	cur, err := a.loadUI(ctx)
	if err != nil {
		return err
	}
	next := cur.clone()
	persist, err := fn(next)
	if err != nil || persist == nil {
		return err
	}
	eff, provs, err := a.effective(next)
	if err != nil {
		return err
	}
	if err := persist(); err != nil {
		return err
	}
	a.install(eff, provs)
	return nil
}

// loadServerSettings reads the web UI's server settings into u.
func (a *App) loadServerSettings(ctx context.Context, u *UIConfig) error {
	v, ok, err := a.Store.Setting(ctx, SettingExternalURL)
	if err != nil {
		return err
	}
	if ok {
		u.externalURL = string(v)
	}
	v, ok, err = a.Store.Setting(ctx, SettingWebhookSecret)
	if err != nil || !ok {
		return err
	}
	box, err := a.secretBox(false)
	if err != nil {
		return fmt.Errorf("web UI webhook secret: cannot decrypt it: %w", err)
	}
	sec, err := box.Open(v)
	if err != nil {
		return fmt.Errorf("web UI webhook secret: cannot decrypt it (was %s replaced?): %w", a.keyPath(), err)
	}
	u.webhookSecret = string(sec)
	return nil
}

// withServerSettings returns the config file with the UI's server settings
// filled in where the file leaves them unset.
func (u *UIConfig) withServerSettings() *config.Config {
	f := u.file
	eu := f.Server.ExternalURL == "" && u.externalURL != ""
	ws := f.Server.WebhookSecret == "" && u.webhookSecret != ""
	if !eu && !ws {
		return f
	}
	c := *f
	if eu {
		c.Server.ExternalURL = u.externalURL
	}
	if ws {
		c.Server.WebhookSecret = u.webhookSecret
	}
	return &c
}

// DeleteMirrorResult reports what DeleteMirror did with the destination
// repositories of the removed rule.
type DeleteMirrorResult struct {
	// Deleted is the number of destination repositories gitmirror owned and
	// deleted; Missing is the number already gone from their site.
	Deleted, Missing int
	// Kept is the number of destinations gitmirror does not own (it neither
	// created nor adopted them); they are never touched.
	Kept int
	// Failed lists destinations that could not be deleted, as
	// "site: owner/name: reason".
	Failed []string
}

// DeleteMirror deletes a rule added in the web UI. With removeCopies it first
// deletes the rule's destination repositories on their sites and forgets
// their ownership: only destinations recorded as owned by gitmirror (it
// created or adopted them) are deleted, so a repository that existed before
// the mirror is never touched. A destination that cannot be deleted is
// reported in Failed and does not stop the others or the rule's removal.
func (a *App) DeleteMirror(ctx context.Context, name string, removeCopies bool) (DeleteMirrorResult, error) {
	var res DeleteMirrorResult
	// Check before touching any copy: a file-defined rule cannot be deleted
	// here, so its copies must not be either.
	switch a.Snapshot().Config.RuleOrigin(name) {
	case "":
		return res, fmt.Errorf("rule %q: %w", name, ErrUnknownEntry)
	case config.OriginFile:
		return res, fmt.Errorf("rule %q is %w and cannot be removed in the web UI", name, config.ErrFileDefined)
	}
	if removeCopies {
		snap := a.Snapshot()
		pairs, err := a.Store.Pairs(ctx)
		if err != nil {
			return res, err
		}
		for _, ps := range pairs {
			k := ps.Key
			if k.Rule != name {
				continue
			}
			_, owned, err := a.Store.OwnershipOf(ctx, k.DstForge, k.DstRepo)
			if err != nil {
				return res, err
			}
			if !owned {
				res.Kept++
				continue
			}
			fail := func(why string) {
				res.Failed = append(res.Failed, k.DstForge+": "+k.DstRepo+": "+why)
			}
			owner, repo, ok := strings.Cut(k.DstRepo, "/")
			if !ok || owner == "" || repo == "" {
				fail("invalid destination name")
				continue
			}
			p, ok := snap.Providers[k.DstForge]
			if !ok {
				fail("the site is no longer configured")
				continue
			}
			del, ok := p.(forge.RepoDeleter)
			if !ok {
				fail("the site cannot delete repositories")
				continue
			}
			switch err := del.DeleteRepo(ctx, owner, repo); {
			case errors.Is(err, forge.ErrNotFound):
				res.Missing++
			case err != nil:
				fail(err.Error())
				continue
			default:
				res.Deleted++
			}
			// The repository is gone (or already was): forget that gitmirror
			// owned it, so a later mirror of the same name starts clean.
			if err := a.Store.ReleaseOwnership(ctx, k.DstForge, k.DstRepo); err != nil {
				fail("ownership not cleared: " + err.Error())
			}
		}
	}
	if err := a.UpdateUI(ctx, func(c *UIConfig) error { return c.DeleteRule(name) }); err != nil {
		return res, err
	}
	return res, nil
}

// disableActionsTimeout bounds one destination's settings update during the
// mass action, so one unresponsive site cannot stall the whole sweep.
const disableActionsTimeout = 20 * time.Second

// DisableActionsResult reports what DisableActionsAll did.
type DisableActionsResult struct {
	// Rules is the number of mirrors whose policy turns Actions off and that
	// have copies; Copies is the number of destinations it changed.
	Rules, Copies int
	// OptedOut lists the mirrors that keep Actions (disable_actions: false);
	// their copies were not touched.
	OptedOut []string
	// Skipped lists destinations it left alone, as "site: owner/name: reason".
	Skipped []string
	// Failed lists destinations it could not change, as
	// "site: owner/name: reason".
	Failed []string
	// Stopped reports that the time budget ran out before every copy was done.
	Stopped bool
}

// DisableActionsAll turns Actions off in the copies of every mirror whose
// effective policy says so, without waiting for each mirror's next run. It
// respects the per-rule opt-in: copies of rules with disable_actions: false
// are never touched. It is idempotent, so running it again is harmless, and it
// only changes the repositories recorded as copies of a configured mirror.
// disableActionsTarget is one mirror whose policy turns Actions off, with its
// recorded copies.
type disableActionsTarget struct {
	rule  string
	pairs []state.PairState
}

// disableActionsTargets groups the copies of every configured mirror whose
// effective policy turns Actions off, and lists the mirrors that opted in.
func (a *App) disableActionsTargets(ctx context.Context) ([]disableActionsTarget, []string, error) {
	var targets []disableActionsTarget
	var optedOut []string
	snap := a.Snapshot()
	pairs, err := a.Store.Pairs(ctx)
	if err != nil {
		return nil, nil, err
	}
	byRule := map[string][]state.PairState{}
	for _, ps := range pairs {
		byRule[ps.Key.Rule] = append(byRule[ps.Key.Rule], ps)
	}
	for _, r := range snap.Config.Rules {
		if !r.Effective(snap.Config.Defaults).DisableActions {
			optedOut = append(optedOut, r.Name)
			continue
		}
		if copies := byRule[r.Name]; len(copies) > 0 {
			targets = append(targets, disableActionsTarget{rule: r.Name, pairs: copies})
		}
	}
	return targets, optedOut, nil
}

// DisableActionsPlan reports what DisableActionsAll would change: how many
// mirrors and copies it would touch, and which mirrors keep Actions because
// they opted in.
func (a *App) DisableActionsPlan(ctx context.Context) (rules, copies int, optedOut []string, err error) {
	targets, optedOut, err := a.disableActionsTargets(ctx)
	if err != nil {
		return 0, 0, nil, err
	}
	for _, t := range targets {
		rules++
		copies += len(t.pairs)
	}
	return rules, copies, optedOut, nil
}

func (a *App) DisableActionsAll(ctx context.Context) (DisableActionsResult, error) {
	var res DisableActionsResult
	snap := a.Snapshot()
	targets, optedOut, err := a.disableActionsTargets(ctx)
	if err != nil {
		return res, err
	}
	res.OptedOut = optedOut
	for _, t := range targets {
		res.Rules++
		for _, ps := range t.pairs {
			if ctx.Err() != nil {
				res.Stopped = true
				return res, nil
			}
			k := ps.Key
			loc := k.DstForge + ": " + k.DstRepo
			owner, repo, ok := strings.Cut(k.DstRepo, "/")
			if !ok || owner == "" || repo == "" {
				res.Failed = append(res.Failed, loc+": invalid destination name")
				continue
			}
			if _, owned, err := a.Store.OwnershipOf(ctx, k.DstForge, k.DstRepo); err != nil {
				return res, err
			} else if !owned {
				res.Skipped = append(res.Skipped, loc+": not a copy gitmirror made or adopted")
				continue
			}
			p, ok := snap.Providers[k.DstForge]
			if !ok {
				res.Failed = append(res.Failed, loc+": the site is no longer configured")
				continue
			}
			f := false
			cctx, cancel := context.WithTimeout(ctx, disableActionsTimeout)
			err := p.UpdateRepoSettings(cctx, owner, repo, forge.Settings{Actions: &f})
			cancel()
			if err != nil {
				res.Failed = append(res.Failed, loc+": "+err.Error())
				continue
			}
			res.Copies++
		}
	}
	return res, nil
}
