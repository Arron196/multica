package execenv

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func TestExtractWorktreeChanges_NonGitDir(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()

	got := ExtractWorktreeChanges(dir)
	if len(got.ChangedFiles) != 0 {
		t.Errorf("expected no changed files in non-git dir, got %v", got.ChangedFiles)
	}
	if got.DiffStat != "" {
		t.Errorf("expected empty DiffStat, got %q", got.DiffStat)
	}
	if got.DiffSummary != "" {
		t.Errorf("expected empty DiffSummary, got %q", got.DiffSummary)
	}
	if got.CommitSHA != "" {
		t.Errorf("expected empty CommitSHA, got %q", got.CommitSHA)
	}
	if got.CommitMessage != "" {
		t.Errorf("expected empty CommitMessage, got %q", got.CommitMessage)
	}
}

func TestExtractWorktreeChanges_EmptyRepo(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()

	runGit(t, dir, "init")
	runGit(t, dir, "config", "user.email", "test@test.com")
	runGit(t, dir, "config", "user.name", "Test")

	got := ExtractWorktreeChanges(dir)
	if len(got.ChangedFiles) != 0 {
		t.Errorf("expected no changed files in empty repo, got %v", got.ChangedFiles)
	}
	if got.CommitSHA != "" {
		t.Errorf("expected empty CommitSHA in empty repo, got %q", got.CommitSHA)
	}
}

func TestExtractWorktreeChanges_WithCommit(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()

	runGit(t, dir, "init")
	runGit(t, dir, "config", "user.email", "test@test.com")
	runGit(t, dir, "config", "user.name", "Test")

	// Create and commit a file.
	os.WriteFile(filepath.Join(dir, "main.go"), []byte("package main\n"), 0o644)
	runGit(t, dir, "add", "main.go")
	runGit(t, dir, "commit", "-m", "initial commit")

	got := ExtractWorktreeChanges(dir)
	if got.CommitSHA == "" {
		t.Fatal("expected non-empty CommitSHA")
	}
	if got.CommitMessage != "initial commit" {
		t.Errorf("CommitMessage = %q, want %q", got.CommitMessage, "initial commit")
	}
	// No uncommitted changes yet.
	if len(got.ChangedFiles) != 0 {
		t.Errorf("expected no changed files, got %v", got.ChangedFiles)
	}
}

func TestExtractWorktreeChanges_WithUncommittedChanges(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()

	runGit(t, dir, "init")
	runGit(t, dir, "config", "user.email", "test@test.com")
	runGit(t, dir, "config", "user.name", "Test")

	// Create and commit a file.
	os.WriteFile(filepath.Join(dir, "main.go"), []byte("package main\n"), 0o644)
	runGit(t, dir, "add", "main.go")
	runGit(t, dir, "commit", "-m", "initial commit")

	// Modify the file and add a new one.
	os.WriteFile(filepath.Join(dir, "main.go"), []byte("package main\n\nfunc main() {}\n"), 0o644)
	os.WriteFile(filepath.Join(dir, "util.go"), []byte("package main\n\nfunc helper() {}\n"), 0o644)

	got := ExtractWorktreeChanges(dir)
	if len(got.ChangedFiles) < 1 {
		t.Fatal("expected at least 1 changed file")
	}

	foundMain := false
	foundUtil := false
	for _, f := range got.ChangedFiles {
		if f == "main.go" {
			foundMain = true
		}
		if f == "util.go" {
			foundUtil = true
		}
	}
	if !foundMain {
		t.Error("expected main.go in changed files")
	}
	if !foundUtil {
		t.Error("expected util.go in changed files")
	}

	if got.DiffStat == "" {
		t.Error("expected non-empty DiffStat")
	}
	if got.DiffSummary == "" {
		t.Error("expected non-empty DiffSummary")
	}
	if got.CommitSHA == "" {
		t.Error("expected non-empty CommitSHA")
	}
}

func TestExtractWorktreeChanges_MultipleCommits(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()

	runGit(t, dir, "init")
	runGit(t, dir, "config", "user.email", "test@test.com")
	runGit(t, dir, "config", "user.name", "Test")

	// First commit.
	os.WriteFile(filepath.Join(dir, "a.txt"), []byte("a"), 0o644)
	runGit(t, dir, "add", "a.txt")
	runGit(t, dir, "commit", "-m", "first commit")

	// Second commit.
	os.WriteFile(filepath.Join(dir, "b.txt"), []byte("b"), 0o644)
	runGit(t, dir, "add", "b.txt")
	runGit(t, dir, "commit", "-m", "second commit")

	got := ExtractWorktreeChanges(dir)
	if !strings.Contains(got.CommitMessage, "second commit") {
		t.Errorf("expected 'second commit', got %q", got.CommitMessage)
	}
}

func TestTruncateOutput(t *testing.T) {
	t.Parallel()

	// Small output unchanged.
	small := []byte("hello")
	if got := truncateOutput(small); string(got) != "hello" {
		t.Errorf("truncateOutput(small) = %q", got)
	}

	// Large output truncated.
	large := make([]byte, maxOutputBytes+100)
	for i := range large {
		large[i] = 'x'
	}
	got := truncateOutput(large)
	if len(got) != maxOutputBytes {
		t.Errorf("expected %d bytes, got %d", maxOutputBytes, len(got))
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
