package hgctl

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/x2x3studio/hgctl/internal/fsx"
	"github.com/x2x3studio/hgctl/internal/proc"
)

// seedProduct lays out a small product in the shared worktree.
func seedProduct(t *testing.T, app *App, files map[string]string) {
	t.Helper()
	for rel, body := range files {
		path := filepath.Join(app.Paths.Shared, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
}

func vaultMTimes(t *testing.T, app *App) map[string]time.Time {
	t.Helper()
	stamps := make(map[string]time.Time)
	err := filepath.Walk(app.Paths.Vault, func(path string, info os.FileInfo, err error) error {
		if err != nil || info.IsDir() {
			return err
		}
		rel, err := filepath.Rel(app.Paths.Vault, path)
		if err != nil {
			return err
		}
		stamps[filepath.ToSlash(rel)] = info.ModTime()
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return stamps
}

// The mirror used to RemoveAll and re-copy the product on every scheduled sync,
// which refreshed every mtime once a minute. Basic Memory's incremental scan
// keys off mtime, so it concluded the whole corpus had changed and re-embedded
// all of it - a local model over 22k vector chunks, 466% CPU for minutes at a
// time, continuously, for a product that had changed by one note. An unchanged
// product must therefore leave the vault byte- and mtime-identical.
func TestMirrorLeavesUnchangedProductUntouched(t *testing.T) {
	app := testApp(t)
	seedProduct(t, app, map[string]string{
		"Home.md":                          "# Home\n",
		"memory/world/a.md":                "retired memory note\n",
		"knowledge/concepts/system/api.md": "knowledge concept\n",
		"knowledge/concepts/deep/topic.md": "deep concept\n",
		"knowledge/index.md":               "# Knowledge\n",
	})
	if err := app.mirrorProductToVault(); err != nil {
		t.Fatal(err)
	}
	before := vaultMTimes(t, app)
	if len(before) != 3 {
		t.Fatalf("expected 3 mirrored knowledge files, got %d: %v", len(before), before)
	}

	// A scheduled sync where shared did not move.
	if err := app.mirrorProductToVault(); err != nil {
		t.Fatal(err)
	}
	for rel, stamp := range vaultMTimes(t, app) {
		if !stamp.Equal(before[rel]) {
			t.Fatalf("%s was rewritten by a no-op mirror (mtime %s -> %s); "+
				"Basic Memory will re-embed it", rel, before[rel], stamp)
		}
	}
}

func TestMirrorPrunesRetiredMemoryRoots(t *testing.T) {
	app := testApp(t)
	seedProduct(t, app, map[string]string{
		"knowledge/concepts/system/api.md": "knowledge concept\n",
	})
	for _, legacy := range []string{"memory/world/old.md", "Home.md", "Hourglass.canvas"} {
		path := filepath.Join(app.Paths.Vault, filepath.FromSlash(legacy))
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte("legacy\n"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if err := app.mirrorProductToVault(); err != nil {
		t.Fatal(err)
	}
	for _, legacy := range []string{"memory", "Home.md", "Hourglass.canvas"} {
		if _, err := os.Stat(filepath.Join(app.Paths.Vault, legacy)); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("retired root %s survived vault pruning: %v", legacy, err)
		}
	}
	if _, err := os.Stat(filepath.Join(app.Paths.Vault, "knowledge", "concepts", "system", "api.md")); err != nil {
		t.Fatalf("knowledge concept missing after pruning retired roots: %v", err)
	}
}

// The trap that makes the obvious fix wrong: Basic Memory rewrites the files it
// indexes (it re-serialises the YAML frontmatter and stamps in a permalink), so
// comparing the vault file against its source finds a difference for nearly
// every note and rewrites the whole product anyway. The manifest hashes the
// SOURCE, so Basic Memory's own edits are invisible to the mirror.
func TestMirrorIgnoresBasicMemorysOwnRewrites(t *testing.T) {
	app := testApp(t)
	seedProduct(t, app, map[string]string{"knowledge/concepts/system/a.md": "---\ntitle: A\n---\nbody\n"})
	if err := app.mirrorProductToVault(); err != nil {
		t.Fatal(err)
	}
	indexed := filepath.Join(app.Paths.Vault, "knowledge", "concepts", "system", "a.md")
	stamped := "---\ntitle: A\npermalink: knowledge/concepts/system/a\n---\nbody\n"
	if err := os.WriteFile(indexed, []byte(stamped), 0o600); err != nil {
		t.Fatal(err)
	}
	before := vaultMTimes(t, app)

	if err := app.mirrorProductToVault(); err != nil {
		t.Fatal(err)
	}
	got, err := os.ReadFile(indexed)
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != stamped {
		t.Fatalf("mirror clobbered Basic Memory's permalink stamp, forcing it to re-stamp and re-embed:\n%s", got)
	}
	if after := vaultMTimes(t, app)["knowledge/concepts/system/a.md"]; !after.Equal(before["knowledge/concepts/system/a.md"]) {
		t.Fatal("mirror touched a file whose source had not changed")
	}
}

func TestMirrorRendersOKFLinksForTheVault(t *testing.T) {
	app := testApp(t)
	knowledge := strings.Join([]string{
		"---",
		"description: |",
		"  ---",
		`aliases: ["[topic](/concepts/leave-frontmatter.md)"]`,
		"---",
		"# Knowledge",
		"",
		"[topic](/concepts/demonware/data/topic.md)",
		`[titled](/concepts/demonware/data/topic.md?view=full#limits "Title")`,
		`[title-duplicate](/concepts/title.md "literal ](/concepts/title.md in title")`,
		"[`](/concepts/leave-code-label.md)`](/concepts/real-after-code-label.md)",
		`[angle](</concepts/angle.md>)`,
		`[space]( /concepts/space.md)`,
		"[multi",
		"line](/concepts/multiline-label.md)",
		"[first](/concepts/one.md) and [second](/concepts/two.md)",
		"[already](/knowledge/concepts/already.md)",
		"[relative](../relative.md)",
		"[anchor](#local)",
		"[external](https://example.test/concepts/external.md)",
		"[similar](/concepts-old/not-a-concept.md)",
		"![image](/concepts/leave-image.md)",
		`\[escaped\](/concepts/leave-escaped.md)`,
		"plain prose ](/concepts/leave-prose.md)",
		"`[inline](/concepts/leave-inline.md)`",
		"`` `[multi-inline](/concepts/leave-multi-inline.md)` ``",
		"<!-- [comment](/concepts/leave-comment.md) -->",
		"<!--",
		"```",
		"[multiline-comment](/concepts/leave-multiline-comment.md)",
		"-->",
		"[after-comment-fence](/concepts/after-comment-fence.md)",
		"`first",
		"[multiline-code](/concepts/leave-multiline-code.md)",
		"last`",
		`![outer [inner]](/concepts/leave-nested-image.md)`,
		`[![alt](/concepts/leave-wrapped-image.md)](/concepts/wrapped-page.md)`,
		"    ```",
		"[after-indented-code](/concepts/after-indented-code.md)",
		"> ````markdown",
		"> [quoted-fence](/concepts/leave-quoted-fence.md)",
		"> ````",
		"",
		"````markdown",
		"[fenced](/concepts/leave-fenced.md)",
		"```",
		"[still-fenced](/concepts/leave-after-short-fence.md)",
		"```` not-a-close",
		"[still-fenced-again](/concepts/leave-after-nonclosing-fence.md)",
		"````",
		"~~~markdown",
		"[tilde-fenced](/concepts/leave-tilde-fenced.md)",
		"~~~",
		"",
	}, "\n")
	seedProduct(t, app, map[string]string{
		"knowledge/concepts/demonware/data/source.md": knowledge,
		"knowledge/index.json":                        `{"link":"](/concepts/leave-json.md)"}`,
	})
	if err := app.mirrorProductToVault(); err != nil {
		t.Fatal(err)
	}

	got, err := os.ReadFile(filepath.Join(app.Paths.Vault, "knowledge", "concepts", "demonware", "data", "source.md"))
	if err != nil {
		t.Fatal(err)
	}
	want := strings.NewReplacer(
		"](/concepts/demonware/data/topic.md)", "](/knowledge/concepts/demonware/data/topic.md)",
		"](/concepts/demonware/data/topic.md?view=full#limits", "](/knowledge/concepts/demonware/data/topic.md?view=full#limits",
		"](/concepts/title.md \"literal", "](/knowledge/concepts/title.md \"literal",
		"](/concepts/real-after-code-label.md)", "](/knowledge/concepts/real-after-code-label.md)",
		"](</concepts/angle.md>", "](</knowledge/concepts/angle.md>",
		"]( /concepts/space.md)", "]( /knowledge/concepts/space.md)",
		"](/concepts/multiline-label.md)", "](/knowledge/concepts/multiline-label.md)",
		"](/concepts/one.md)", "](/knowledge/concepts/one.md)",
		"](/concepts/two.md)", "](/knowledge/concepts/two.md)",
		"](/concepts/after-comment-fence.md)", "](/knowledge/concepts/after-comment-fence.md)",
		"](/concepts/wrapped-page.md)", "](/knowledge/concepts/wrapped-page.md)",
		"](/concepts/after-indented-code.md)", "](/knowledge/concepts/after-indented-code.md)",
	).Replace(knowledge)
	if string(got) != want {
		t.Fatalf("Knowledge links were not rendered for the vault:\n%s", got)
	}
	source, err := os.ReadFile(filepath.Join(app.Paths.Shared, "knowledge", "concepts", "demonware", "data", "source.md"))
	if err != nil {
		t.Fatal(err)
	}
	if string(source) != knowledge {
		t.Fatalf("vault rendering changed the canonical OKF source:\n%s", source)
	}
	stamped := string(got) + "<!-- Basic Memory local metadata -->\n"
	if err := os.WriteFile(filepath.Join(app.Paths.Vault, "knowledge", "concepts", "demonware", "data", "source.md"), []byte(stamped), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := app.mirrorProductToVault(); err != nil {
		t.Fatal(err)
	}
	preserved, err := os.ReadFile(filepath.Join(app.Paths.Vault, "knowledge", "concepts", "demonware", "data", "source.md"))
	if err != nil {
		t.Fatal(err)
	}
	if string(preserved) != stamped {
		t.Fatalf("no-op mirror clobbered Basic Memory's adapted Knowledge copy:\n%s", preserved)
	}
	for rel, wantBody := range map[string]string{
		"knowledge/index.json": `{"link":"](/concepts/leave-json.md)"}`,
	} {
		body, err := os.ReadFile(filepath.Join(app.Paths.Vault, filepath.FromSlash(rel)))
		if err != nil {
			t.Fatal(err)
		}
		if string(body) != wantBody {
			t.Fatalf("mirror rewrote %s outside the Knowledge Markdown adapter: %q", rel, body)
		}
	}
}

func TestMirrorSchemaUpgradeRebuildsVaultAndInvalidatesIndexReceipt(t *testing.T) {
	app := testApp(t)
	const rel = "knowledge/concepts/demonware/data/source.md"
	seedProduct(t, app, map[string]string{rel: "[topic](/concepts/demonware/data/topic.md)\n"})

	path := filepath.Join(app.Paths.Vault, filepath.FromSlash(rel))
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte("old unadapted vault copy\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	sources, err := scanProductSources(app.Paths.Shared)
	if err != nil {
		t.Fatal(err)
	}
	if err := fsx.WriteJSON(app.Paths.VaultMirror, vaultMirror{
		SchemaVersion: vaultMirrorSchemaVersion - 1,
		Sources:       sources,
	}, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(app.Paths.IndexedSHA, []byte("stale receipt\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	if err := app.mirrorProductToVault(); err != nil {
		t.Fatal(err)
	}
	got, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != "[topic](/knowledge/concepts/demonware/data/topic.md)\n" {
		t.Fatalf("schema upgrade did not re-render the vault: %q", got)
	}
	if _, err := os.Stat(app.Paths.IndexedSHA); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("schema upgrade kept a receipt for the old vault rendering: %v", err)
	}
	_, currentSchema := app.loadVaultMirror()
	if !currentSchema {
		t.Fatal("schema upgrade did not write a current manifest")
	}
}

func TestMirrorSchemaUpgradeStopsBeforeWritesWhenReceiptCannotBeInvalidated(t *testing.T) {
	app := testApp(t)
	const rel = "knowledge/concepts/demonware/data/source.md"
	seedProduct(t, app, map[string]string{rel: "[topic](/concepts/demonware/data/topic.md)\n"})

	path := filepath.Join(app.Paths.Vault, filepath.FromSlash(rel))
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	const oldVault = "old vault generation\n"
	if err := os.WriteFile(path, []byte(oldVault), 0o600); err != nil {
		t.Fatal(err)
	}
	sources, err := scanProductSources(app.Paths.Shared)
	if err != nil {
		t.Fatal(err)
	}
	if err := fsx.WriteJSON(app.Paths.VaultMirror, vaultMirror{
		SchemaVersion: vaultMirrorSchemaVersion - 1,
		Sources:       sources,
	}, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(app.Paths.IndexedSHA, "block-remove"), 0o700); err != nil {
		t.Fatal(err)
	}

	if err := app.mirrorProductToVault(); err == nil {
		t.Fatal("schema upgrade succeeded without invalidating the old index receipt")
	}
	got, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != oldVault {
		t.Fatalf("schema upgrade wrote the vault before invalidating its receipt: %q", got)
	}
	_, currentSchema := app.loadVaultMirror()
	if currentSchema {
		t.Fatal("failed schema upgrade advanced the mirror manifest")
	}
}

func TestMirrorPropagatesRealChanges(t *testing.T) {
	app := testApp(t)
	seedProduct(t, app, map[string]string{
		"knowledge/concepts/a.md":      "note a\n",
		"knowledge/concepts/deep/c.md": "note c\n",
	})
	if err := app.mirrorProductToVault(); err != nil {
		t.Fatal(err)
	}
	before := vaultMTimes(t, app)

	// Edit one note, delete another (with its now-empty directory), add a third.
	seedProduct(t, app, map[string]string{
		"knowledge/concepts/a.md":   "note a, revised\n",
		"knowledge/concepts/new.md": "note new\n",
	})
	if err := os.Remove(filepath.Join(app.Paths.Shared, "knowledge", "concepts", "deep", "c.md")); err != nil {
		t.Fatal(err)
	}
	// Sleep past the filesystem's mtime resolution so a rewrite is detectable.
	time.Sleep(15 * time.Millisecond)
	if err := app.mirrorProductToVault(); err != nil {
		t.Fatal(err)
	}

	body, err := os.ReadFile(filepath.Join(app.Paths.Vault, "knowledge", "concepts", "a.md"))
	if err != nil {
		t.Fatal(err)
	}
	if string(body) != "note a, revised\n" {
		t.Fatalf("edited note not propagated: %q", body)
	}
	if after := vaultMTimes(t, app)["knowledge/concepts/a.md"]; after.Equal(before["knowledge/concepts/a.md"]) {
		t.Fatal("edited note kept its old mtime, so Basic Memory will never re-index it")
	}
	if _, err := os.Stat(filepath.Join(app.Paths.Vault, "knowledge", "concepts", "new.md")); err != nil {
		t.Fatalf("added note not mirrored: %v", err)
	}
	if _, err := os.Stat(filepath.Join(app.Paths.Vault, "knowledge", "concepts", "deep", "c.md")); !os.IsNotExist(err) {
		t.Fatal("deleted note survived in the vault and stays recallable")
	}
	if _, err := os.Stat(filepath.Join(app.Paths.Vault, "knowledge", "concepts", "deep")); !os.IsNotExist(err) {
		t.Fatal("emptied directory was left behind for Basic Memory to scan")
	}
}

// The manifest is a cache, never a source of truth. Losing it, or finding a
// vault file gone, must cost one re-copy - not a permanently stale mirror.
func TestMirrorSelfHeals(t *testing.T) {
	app := testApp(t)
	seedProduct(t, app, map[string]string{"knowledge/concepts/a.md": "note a\n"})
	if err := app.mirrorProductToVault(); err != nil {
		t.Fatal(err)
	}
	indexed := filepath.Join(app.Paths.Vault, "knowledge", "concepts", "a.md")

	// A vault file vanishes while the manifest still calls it current.
	if err := os.Remove(indexed); err != nil {
		t.Fatal(err)
	}
	if err := app.mirrorProductToVault(); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(indexed); err != nil {
		t.Fatalf("missing vault file not restored: %v", err)
	}

	// A corrupt manifest degrades to a full re-copy rather than failing the sync.
	if err := os.WriteFile(app.Paths.VaultMirror, []byte("{not json"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := app.mirrorProductToVault(); err != nil {
		t.Fatalf("corrupt manifest failed the sync instead of rebuilding: %v", err)
	}
	manifest, currentSchema := app.loadVaultMirror()
	if !currentSchema || manifest["knowledge/concepts/a.md"] == "" {
		t.Fatal("manifest was not rebuilt")
	}
}

// Basic Memory keeps its own files in the vault (.obsidian/, scratch). The
// mirror owns only the product roots and must not delete the rest.
func TestMirrorLeavesNonProductFilesAlone(t *testing.T) {
	app := testApp(t)
	seedProduct(t, app, map[string]string{"knowledge/concepts/a.md": "note a\n"})
	if err := os.MkdirAll(filepath.Join(app.Paths.Vault, ".obsidian"), 0o700); err != nil {
		t.Fatal(err)
	}
	foreign := filepath.Join(app.Paths.Vault, ".obsidian", "workspace.json")
	if err := os.WriteFile(foreign, []byte("{}"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := app.mirrorProductToVault(); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(foreign); err != nil {
		t.Fatalf("mirror deleted Basic Memory's own file: %v", err)
	}
}

// gitProduct makes a shared-like repo and returns a commit function.
func gitProduct(t *testing.T, dir string) func(files map[string]string, message string) string {
	t.Helper()
	ctx := testContext(t)
	run := func(args ...string) string {
		t.Helper()
		out, err := proc.Run(ctx, dir, "git", args...)
		if err != nil {
			t.Fatalf("git %s: %v", strings.Join(args, " "), err)
		}
		return out
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	run("init", "--quiet")
	run("config", "user.name", "hgctl-test")
	run("config", "user.email", "hgctl-test@example.invalid")
	return func(files map[string]string, message string) string {
		t.Helper()
		for rel, body := range files {
			path := filepath.Join(dir, filepath.FromSlash(rel))
			if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
				t.Fatal(err)
			}
		}
		run("add", "--all")
		run("commit", "--quiet", "--allow-empty", "-m", message)
		return strings.TrimSpace(run("rev-parse", "HEAD"))
	}
}

// reflect advances its cursor past a noop slice with an EMPTY commit, which moves
// the SHA the index receipt keys on while leaving every indexed file identical.
// Reindexing there costs a full local-embedding-model load for nothing.
func TestProductUnchangedAcrossACursorOnlyCommit(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "shared")
	commit := gitProduct(t, dir)
	first := commit(map[string]string{"knowledge/concepts/a.md": "note a\n"}, "compile")
	cursorOnly := commit(nil, "project: advance cursor over noop slice")

	if !productUnchangedBetween(testContext(t), dir, first, cursorOnly) {
		t.Fatal("a cursor-only commit was treated as a product change; every noop slice reindexes the corpus")
	}
	edited := commit(map[string]string{"knowledge/concepts/a.md": "note a, revised\n"}, "compile")
	if productUnchangedBetween(testContext(t), dir, cursorOnly, edited) {
		t.Fatal("a real product edit was skipped; recall would go permanently stale")
	}
	added := commit(map[string]string{"knowledge/index.md": "# Knowledge\n"}, "index")
	if productUnchangedBetween(testContext(t), dir, edited, added) {
		t.Fatal("a new knowledge/index.md was skipped")
	}
}

// The two mistakes are not symmetric. A wrong "changed" costs one reindex; a
// wrong "unchanged" writes a receipt claiming the mirror is indexed when it is
// not, and recall stays stale with nothing reporting it. So every ambiguous
// input must answer false.
func TestProductUnchangedIsConservative(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "shared")
	commit := gitProduct(t, dir)
	head := commit(map[string]string{"knowledge/concepts/a.md": "note a\n"}, "compile")
	ctx := testContext(t)

	for _, tc := range []struct{ name, from, to string }{
		{"no receipt yet", "", head},
		{"empty head", head, ""},
		{"same commit is decided by the caller", head, head},
		{"unknown from", "0000000000000000000000000000000000000000", head},
		{"unknown to", head, "0000000000000000000000000000000000000000"},
		{"not a repository at all", "", ""},
	} {
		if productUnchangedBetween(ctx, dir, tc.from, tc.to) {
			t.Errorf("%s: answered unchanged, which would skip a needed reindex", tc.name)
		}
	}
}

// Only the product roots decide. A change confined to something the vault never
// mirrors must not force a reindex.
func TestProductUnchangedIgnoresNonProductPaths(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "shared")
	commit := gitProduct(t, dir)
	first := commit(map[string]string{"knowledge/concepts/a.md": "note a\n"}, "compile")
	other := commit(map[string]string{"README.md": "not part of the product\n"}, "docs")

	if !productUnchangedBetween(testContext(t), dir, first, other) {
		t.Fatal("a change outside knowledge/ forced a reindex")
	}
}

// The denominator doctor compares the index against. Counting the wrong thing
// makes the check either useless (0 notes always passes) or a liar.
func TestProductNoteCountSeesOnlyProductMarkdown(t *testing.T) {
	vault := t.TempDir()
	for rel, body := range map[string]string{
		"Home.md":                      "# Legacy Home\n",
		"memory/world/legacy.md":       "legacy\n",
		"knowledge/index.md":           "# Knowledge\n",
		"knowledge/concepts/a.md":      "a\n",
		"knowledge/concepts/deep/b.md": "b\n",
		"knowledge/concepts/c.md":      "c\n",
		"knowledge/concepts/notes.txt": "not markdown\n",
		".obsidian/workspace.json":     "{}\n",
		"scratch/d.md":                 "outside the product roots\n",
	} {
		path := filepath.Join(vault, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if got := productNoteCount(vault); got != 4 {
		t.Fatalf("counted %d, want 4 (knowledge/index.md plus three concepts; legacy memory, .txt, .obsidian and scratch/ are not the product)", got)
	}
	if got := productNoteCount(filepath.Join(vault, "does-not-exist")); got != 0 {
		t.Fatalf("a missing vault counted %d, want 0", got)
	}
}
