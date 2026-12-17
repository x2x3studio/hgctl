package hgctl

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestManagedClientRecallInstructionsLifecycle(t *testing.T) {
	path := filepath.Join(t.TempDir(), ".claude", "CLAUDE.md")

	// Fresh file: created with managed block.
	if err := upsertManagedInstructionBlock(path, managedClientRecallInstructions); err != nil {
		t.Fatal(err)
	}
	ok, err := managedInstructionBlockCurrent(path, managedClientRecallInstructions)
	if err != nil || !ok {
		t.Fatalf("expected managed block to be current: ok=%v err=%v", ok, err)
	}

	// Removal when file only held the managed block removes the file cleanly.
	if err := removeManagedInstructionBlock(path); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expected empty file to be deleted on uninstall, err=%v", err)
	}

	// Existing user content must be preserved byte-for-byte around upsert, update, and removal.
	userContent := "1. Always reply in Chinese.\n2. Keep commits focused.\n"
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(userContent), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := upsertManagedInstructionBlock(path, managedClientRecallInstructions); err != nil {
		t.Fatal(err)
	}
	got, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(string(got), userContent) || !strings.Contains(string(got), clientInstructionsStart) {
		t.Fatalf("unexpected merged file:\n%s", got)
	}

	// Idempotent second upsert does not duplicate markers.
	if err := upsertManagedInstructionBlock(path, managedClientRecallInstructions); err != nil {
		t.Fatal(err)
	}
	got2, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Count(string(got2), clientInstructionsStart) != 1 {
		t.Fatalf("managed block duplicated:\n%s", got2)
	}

	// Updating block replaces only between markers.
	oldBlock := clientInstructionsStart + "\nold text\n" + clientInstructionsEnd
	if err := upsertManagedInstructionBlock(path, oldBlock); err != nil {
		t.Fatal(err)
	}
	if err := upsertManagedInstructionBlock(path, managedClientRecallInstructions); err != nil {
		t.Fatal(err)
	}
	got3, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(got3), "old text") || !strings.HasPrefix(string(got3), userContent) {
		t.Fatalf("in-place update damaged file:\n%s", got3)
	}

	// Removal restores exact user content.
	if err := removeManagedInstructionBlock(path); err != nil {
		t.Fatal(err)
	}
	restored, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if string(restored) != userContent {
		t.Fatalf("restored=%q, want %q", string(restored), userContent)
	}
}

func TestManagedClientRecallInstructionsRefusesCorruptedMarkers(t *testing.T) {
	path := filepath.Join(t.TempDir(), "CLAUDE.md")
	if err := os.WriteFile(path, []byte("user text\n"+clientInstructionsStart+"\nmissing end\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := upsertManagedInstructionBlock(path, managedClientRecallInstructions); err == nil {
		t.Fatal("expected error on missing end marker")
	}
	if err := removeManagedInstructionBlock(path); err == nil {
		t.Fatal("expected error on remove with missing end marker")
	}
}
