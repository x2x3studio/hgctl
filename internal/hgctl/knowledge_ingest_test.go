package hgctl

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/x2x3studio/hgctl/internal/config"
	"github.com/x2x3studio/hgctl/internal/event"
	"github.com/x2x3studio/hgctl/internal/ingest"
)

func TestKnowledgeIngesterUsesKnowledgeLedgerAndOutbox(t *testing.T) {
	app := testApp(t)
	t.Setenv("HOME", app.Paths.Home)
	if err := app.Paths.EnsureDirs(); err != nil {
		t.Fatal(err)
	}

	path := filepath.Join(app.Paths.Home, ".claude", "projects", "proj", "session.jsonl")
	writeSessionFile(t, path, strings.Join([]string{
		claudeLine(t, "session-id", "/workspace/project", "user", "2026-07-01T00:00:00Z", "Please document the queue architecture and why it uses one branch per machine."),
		claudeLine(t, "session-id", "/workspace/project", "assistant", "2026-07-01T00:00:01Z", "The queue keeps producers isolated and lets one central writer publish shared products."),
	}, "\n")+"\n")

	id := config.Identity{ID: "00000000-0000-4000-8000-000000000000", Hostname: "test"}
	clients, _ := ingest.Clients("claude")
	lane := app.knowledgeIngester()
	marks, err := lane.LoadLedger()
	if err != nil {
		t.Fatal(err)
	}
	n, _, err := lane.Run(id, marks, clients, 0, 0, 0)
	if err != nil {
		t.Fatalf("knowledge ingest: %v", err)
	}
	if n != 1 {
		t.Fatalf("knowledge emitted %d events, want 1", n)
	}
	if err := lane.SaveLedger(marks); err != nil {
		t.Fatal(err)
	}

	knowledgeFiles, err := filepath.Glob(filepath.Join(app.Paths.KnowledgeOutbox, "*.md"))
	if err != nil || len(knowledgeFiles) != 1 {
		t.Fatalf("knowledge outbox files=%v err=%v", knowledgeFiles, err)
	}
	memoryFiles, err := filepath.Glob(filepath.Join(app.Paths.Outbox, "*.md"))
	if err != nil || len(memoryFiles) != 0 {
		t.Fatalf("retired memory outbox received files=%v err=%v", memoryFiles, err)
	}

	knowledgeMarks, err := lane.LoadLedger()
	if err != nil || len(knowledgeMarks) == 0 {
		t.Fatalf("knowledge ledger did not advance: marks=%v err=%v", knowledgeMarks, err)
	}
	n, _, err = lane.Run(id, knowledgeMarks, clients, 0, 0, 0)
	if err != nil || n != 0 {
		t.Fatalf("unchanged transcript emitted %d, err=%v", n, err)
	}
}

func TestQueuePublishesOnlyKnowledgeLane(t *testing.T) {
	app, origin, branch := setupBulkQueue(t)
	state := config.State{RepoURL: origin, QueueBranch: branch}
	if err := app.Paths.EnsureDirs(); err != nil {
		t.Fatal(err)
	}
	captured := time.Date(2026, 7, 1, 0, 0, 0, 0, time.UTC)
	if err := event.Enqueue(app.Paths.Outbox, event.Raw{CapturedAt: captured, Client: "claude", Machine: "m", Body: "retired memory lane event"}); err != nil {
		t.Fatal(err)
	}
	if err := event.Enqueue(app.Paths.KnowledgeOutbox, event.Raw{CapturedAt: captured.Add(time.Second), Client: "claude", Machine: "m", Body: "knowledge lane event"}); err != nil {
		t.Fatal(err)
	}

	delivered, err := app.drainOutboxToQueue(testContext(t), state)
	if err != nil {
		t.Fatal(err)
	}
	if delivered != 1 {
		t.Fatalf("delivered=%d, want 1", delivered)
	}
	tracked := strings.Fields(runGitTest(t, app.Paths.Queue, "ls-tree", "-r", "--name-only", "HEAD"))
	var memoryPath, knowledgePath bool
	for _, path := range tracked {
		memoryPath = memoryPath || strings.HasPrefix(path, "memory/events/") && strings.HasSuffix(path, ".md")
		knowledgePath = knowledgePath || strings.HasPrefix(path, "knowledge/events/") && strings.HasSuffix(path, ".md")
	}
	if memoryPath || !knowledgePath {
		t.Fatalf("expected only knowledge/events/*.md, got: %v", tracked)
	}
	entries, err := os.ReadDir(app.Paths.KnowledgeOutbox)
	if err != nil {
		t.Fatal(err)
	}
	for _, entry := range entries {
		if strings.HasSuffix(entry.Name(), ".md") {
			t.Fatalf("knowledge outbox retained %s after successful push", entry.Name())
		}
	}
}

func TestBulkPushFailureRetainsKnowledgeOutbox(t *testing.T) {
	app, origin, branch := setupBulkQueue(t)
	state := config.State{RepoURL: origin, QueueBranch: branch}
	if err := app.Paths.EnsureDirs(); err != nil {
		t.Fatal(err)
	}
	captured := time.Date(2026, 7, 1, 0, 0, 0, 0, time.UTC)
	if err := event.Enqueue(app.Paths.KnowledgeOutbox, event.Raw{CapturedAt: captured, Client: "claude", Machine: "m", Body: "knowledge"}); err != nil {
		t.Fatal(err)
	}
	runGitTest(t, app.Paths.Queue, "remote", "set-url", "--push", "origin", filepath.Join(t.TempDir(), "missing.git"))
	if _, err := app.drainOutboxToQueue(testContext(t), state); err == nil {
		t.Fatal("expected push failure")
	}
	files, err := filepath.Glob(filepath.Join(app.Paths.KnowledgeOutbox, "*.md"))
	if err != nil || len(files) != 1 {
		t.Fatalf("knowledge recovery source files=%v err=%v", files, err)
	}
}

func TestIngestTargetSelection(t *testing.T) {
	app := testApp(t)
	for target, want := range map[string]int{"knowledge": 1, "all": 1} {
		lanes, ok := app.ingestLanes(target)
		if !ok || len(lanes) != want {
			t.Fatalf("target %s: ok=%v lanes=%d, want %d", target, ok, len(lanes), want)
		}
	}
	for _, bad := range []string{"memory", "other"} {
		if _, ok := app.ingestLanes(bad); ok {
			t.Fatalf("unsupported target %q accepted", bad)
		}
	}
}
