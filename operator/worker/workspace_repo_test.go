package main

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// A workspace initialised before its Task referenced a repository picks the
// repository up as origin and, having no commits, starts from its default branch.
func TestEmptyWorkspaceAttachesReferencedRepository(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	git := func(cwd string, args ...string) string {
		t.Helper()
		cmd := exec.Command("git", args...)
		cmd.Dir = cwd
		cmd.Env = append(os.Environ(), "GIT_AUTHOR_NAME=t", "GIT_AUTHOR_EMAIL=t@t", "GIT_COMMITTER_NAME=t", "GIT_COMMITTER_EMAIL=t@t")
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
		return strings.TrimSpace(string(out))
	}
	source := filepath.Join(dir, "source")
	os.MkdirAll(source, 0755)
	git(source, "init", "-b", "trunk")
	os.WriteFile(filepath.Join(source, "README"), []byte("kube"), 0644)
	git(source, "add", ".")
	git(source, "commit", "-m", "init")
	git(dir, "clone", "--bare", source, filepath.Join(dir, "org", "kube.git"))
	repo := filepath.Join(dir, "workspace")
	os.MkdirAll(repo, 0755)
	git(repo, "init")
	t.Setenv("AGENT_FORGE_URL", dir)
	t.Setenv("AGENT_REPOSITORY", "org/kube")
	if err := attachRepository(ctx, repo); err != nil {
		t.Fatal(err)
	}
	if got := git(repo, "show", "-s", "--format=%s", "HEAD"); got != "init" {
		t.Fatalf("HEAD %q", got)
	}
	// A second call leaves an attached workspace alone.
	if err := attachRepository(ctx, repo); err != nil {
		t.Fatal(err)
	}
}
