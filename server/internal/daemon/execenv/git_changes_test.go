package execenv

import (
	"os"
	"os/exec"
	"path/filepath"
	"testing"
)

func TestExtractWorktreeChanges_EmptyDir(t *testing.T) {
	changes := ExtractWorktreeChanges("")
	if len(changes.ChangedFiles) != 0 {
		t.Errorf("expected no changed files for empty dir, got %d", len(changes.ChangedFiles))
	}
}

func TestExtractWorktreeChanges_NonGitDir(t *testing.T) {
	dir := t.TempDir()
	changes := ExtractWorktreeChanges(dir)
	if len(changes.ChangedFiles) != 0 {
		t.Errorf("expected no changed files for non-git dir, got %d", len(changes.ChangedFiles))
	}
	if changes.CommitSHA != "" {
		t.Errorf("expected empty commit SHA for non-git dir, got %q", changes.CommitSHA)
	}
}

func TestExtractWorktreeChanges_UncommittedChanges(t *testing.T) {
	dir := t.TempDir()

	// Initialize a git repo.
	runGit(t, dir, "init")
	runGit(t, dir, "config", "user.email", "test@test.com")
	runGit(t, dir, "config", "user.name", "Test")

	// Create and commit a file.
	if err := os.WriteFile(filepath.Join(dir, "README.md"), []byte("hello"), 0o644); err != nil {
		t.Fatal(err)
	}
	runGit(t, dir, "add", ".")
	runGit(t, dir, "commit", "-m", "initial commit")

	// Modify the file.
	if err := os.WriteFile(filepath.Join(dir, "README.md"), []byte("hello world"), 0o644); err != nil {
		t.Fatal(err)
	}

	changes := ExtractWorktreeChanges(dir)
	if len(changes.ChangedFiles) != 1 {
		t.Fatalf("expected 1 changed file, got %d", len(changes.ChangedFiles))
	}
	if changes.ChangedFiles[0] != "README.md" {
		t.Errorf("expected changed file README.md, got %q", changes.ChangedFiles[0])
	}
	if changes.CommitSHA == "" {
		t.Error("expected non-empty commit SHA")
	}
}

func TestExtractWorktreeChanges_NewFile(t *testing.T) {
	dir := t.TempDir()

	runGit(t, dir, "init")
	runGit(t, dir, "config", "user.email", "test@test.com")
	runGit(t, dir, "config", "user.name", "Test")

	// Create initial commit.
	if err := os.WriteFile(filepath.Join(dir, "a.txt"), []byte("a"), 0o644); err != nil {
		t.Fatal(err)
	}
	runGit(t, dir, "add", ".")
	runGit(t, dir, "commit", "-m", "init")

	// Add a new file.
	if err := os.WriteFile(filepath.Join(dir, "b.txt"), []byte("b"), 0o644); err != nil {
		t.Fatal(err)
	}

	changes := ExtractWorktreeChanges(dir)
	found := false
	for _, f := range changes.ChangedFiles {
		if f == "b.txt" {
			found = true
			break
		}
	}
	if !found {
		t.Errorf("expected b.txt in changed files, got %v", changes.ChangedFiles)
	}
}

func TestExtractWorktreeChanges_Truncation(t *testing.T) {
	changes := WorktreeChanges{
		ChangedFiles: make([]string, maxChangedFiles+10),
		DiffStat:     string(make([]byte, maxDiffStatBytes+100)),
	}
	for i := range changes.ChangedFiles {
		changes.ChangedFiles[i] = "file"
	}

	truncated := truncateChanges(changes)
	if len(truncated.ChangedFiles) != maxChangedFiles {
		t.Errorf("expected %d files after truncation, got %d", maxChangedFiles, len(truncated.ChangedFiles))
	}
	if !truncated.Truncated {
		t.Error("expected Truncated flag to be true")
	}
	if len(truncated.DiffSummary) > maxSummaryBytes+20 { // +20 for "... [truncated]" suffix
		t.Errorf("DiffSummary too long: %d bytes", len(truncated.DiffSummary))
	}
}

func runGit(t *testing.T, dir string, args ...string) {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("git %v failed: %v\n%s", args, err, out)
	}
}
