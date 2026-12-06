package app

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"gitmirror/internal/config"
	"gitmirror/internal/forge"
	"gitmirror/internal/state"
)

// treeOf lists every file and directory under dir, files with their size
// and modification time.
func treeOf(t *testing.T, dir string) map[string]string {
	t.Helper()
	out := map[string]string{}
	err := filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			// NTFS updates directory times lazily: compare names only.
			out[p] = "dir"
			return nil
		}
		fi, err := d.Info()
		if err != nil {
			return err
		}
		out[p] = fi.ModTime().Format(time.RFC3339Nano) + " " + fi.Mode().String() + " " + strconv.FormatInt(fi.Size(), 10)
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return out
}

func TestPreviewDoesNotFetch(t *testing.T) {
	f := newUIFixture(t)
	f.addUISource("carol", "c1")
	a := f.build(f.options())
	ctx := context.Background()
	if err := a.UpdateUI(ctx, addUISourceForgeAndRule); err != nil {
		t.Fatal(err)
	}
	if res, err := a.Sync(ctx, []string{"ui1"}, nil, false, "cli"); err != nil || len(res.Reports) != 1 || res.Reports[0].Status != state.RunOK {
		t.Fatalf("first sync: %v %+v", err, res)
	}
	cache := a.Engine.CacheDir
	before := treeOf(t, cache)
	if len(before) < 2 {
		t.Fatalf("cache is empty after a sync: %v", before)
	}
	time.Sleep(20 * time.Millisecond) // let a rewrite show in the modification times
	same := func(*UIConfig) error { return nil }
	res, err := a.Preview(ctx, same, "ui1")
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Reports) != 1 || res.Reports[0].Status != state.RunOK || strings.Contains(strings.Join(res.Reports[0].Actions, "\n"), "create repository") {
		t.Fatalf("preview of an existing destination: %+v", res.Reports)
	}
	after := treeOf(t, cache)
	for p, v := range after {
		if before[p] != v {
			t.Errorf("Preview changed the cache: %s: %q -> %q", p, before[p], v)
		}
	}
	if len(after) != len(before) {
		t.Errorf("Preview changed the cache: %d entries, was %d", len(after), len(before))
	}
	if t.Failed() {
		t.FailNow()
	}

	// Another sync holds the pair's cache lock: Preview does not wait for it.
	var lock string
	for p := range before {
		if strings.HasSuffix(p, ".git") && filepath.Dir(p) == cache {
			lock = p + ".lock"
		}
	}
	if lock == "" {
		t.Fatalf("no cache repository in %v", before)
	}
	if err := os.WriteFile(lock, []byte("1 test\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Remove(lock) })
	pctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	start := time.Now()
	res, err = a.Preview(pctx, same, "ui1")
	if err != nil {
		t.Fatal(err)
	}
	if took := time.Since(start); took > 3*time.Second || len(res.Reports) != 1 || res.Reports[0].Status != state.RunOK {
		t.Fatalf("preview while the cache is locked took %v: %+v", took, res.Reports)
	}
}

// TestPreviewGivesUpWhenASiteHangs checks that Preview always answers: a forge
// that stops answering is cut off by previewResolveTimeout and reported as
// ErrPreviewTimeout, instead of leaving the web UI request hanging until the
// browser gives up (the UI's write timeout does not stop a handler).
func TestPreviewGivesUpWhenASiteHangs(t *testing.T) {
	f := newUIFixture(t)
	f.addUISource("carol", "c1")
	gate := &blocker{Provider: f.uisrc}
	o := f.options()
	o.Providers["uisrc"] = gate
	a := f.build(o)
	// A repository rule, so resolving it reads the repository (GetRepo,
	// which the gate holds) rather than listing the account.
	addRule := func(u *UIConfig) error {
		if err := u.PutForge("uisrc", config.Forge{Type: "fake", Token: uiToken}); err != nil {
			return err
		}
		return u.PutRule(config.Rule{
			Name: "ui1",
			From: config.Source{Forge: "uisrc", Repo: "carol/c1"},
			To:   config.Dest{Forge: "dst", Owner: "carolm"},
		})
	}
	if err := a.UpdateUI(context.Background(), addRule); err != nil {
		t.Fatal(err)
	}
	old := previewResolveTimeout
	previewResolveTimeout = 50 * time.Millisecond
	t.Cleanup(func() {
		previewResolveTimeout = old
		gate.open() // release the blocked GetRepo, if it is still waiting
	})
	gate.arm()
	start := time.Now()
	_, err := a.Preview(context.Background(), func(*UIConfig) error { return nil }, "ui1")
	took := time.Since(start)
	if !errors.Is(err, ErrPreviewTimeout) {
		t.Fatalf("Preview = %v after %v, want ErrPreviewTimeout", err, took)
	}
	if took > 10*time.Second {
		t.Fatalf("Preview took %v although the site never answered", took)
	}
}

// TestPreviewAnswersWhenOnlyAnotherMirrorHangs covers the reported bug: a
// mirror that copies to the same destination had a source that stopped
// answering, so every preview waited for it (and the UI's write timeout then
// dropped the response). The rule's own sites answer, so the preview must
// wait at most previewResolveTimeout for the other one and still plan.
func TestPreviewAnswersWhenOnlyAnotherMirrorHangs(t *testing.T) {
	f := newUIFixture(t)
	f.addUISource("carol", "c1")
	if err := f.src.AddRepo(forge.Repo{Owner: "alice", Name: "one", DefaultBranch: "main"}); err != nil {
		t.Fatal(err)
	}
	gate := &blocker{Provider: f.uisrc}
	o := f.options()
	o.Providers["uisrc"] = gate
	a := f.build(o)
	err := a.UpdateUI(context.Background(), func(u *UIConfig) error {
		if err := u.PutForge("uisrc", config.Forge{Type: "fake", Token: uiToken}); err != nil {
			return err
		}
		// A second mirror into the same destination, from the site that hangs.
		return u.PutRule(config.Rule{
			Name: "hang",
			From: config.Source{Forge: "uisrc", Repo: "carol/c1"},
			To:   config.Dest{Forge: "dst", Owner: "carolm"},
		})
	})
	if err != nil {
		t.Fatal(err)
	}
	old := previewResolveTimeout
	previewResolveTimeout = 50 * time.Millisecond
	t.Cleanup(func() {
		previewResolveTimeout = old
		gate.open()
	})
	gate.arm()
	start := time.Now()
	res, err := a.Preview(context.Background(), func(*UIConfig) error { return nil }, "r1")
	took := time.Since(start)
	if err != nil {
		t.Fatalf("Preview of r1 = %v after %v", err, took)
	}
	if took > 10*time.Second {
		t.Fatalf("Preview waited %v for the other mirror", took)
	}
	if len(res.Reports) != 1 || res.Reports[0].Status != state.RunOK {
		t.Fatalf("preview of r1: %+v", res.Reports)
	}
}
