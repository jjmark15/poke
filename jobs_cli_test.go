package main

import (
	"bytes"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestRunJobsRequiresStartSeparator(t *testing.T) {
	var stdout, stderr bytes.Buffer
	code := runJobs(os.Args[0], testRuntimeDir(t), []string{"start", "/bin/sh"}, &stdout, &stderr)
	if code != 2 || stdout.Len() != 0 || !strings.Contains(stderr.String(), "usage:") {
		t.Fatalf("exit %d, stdout %q, stderr %q", code, &stdout, &stderr)
	}
}

func TestRunJobsRejectsRemovedMCPCommand(t *testing.T) {
	var stdout, stderr bytes.Buffer
	args := []string{"mcp", "--workdir", t.TempDir(), "--allow-start"}
	code := runJobs(os.Args[0], testRuntimeDir(t), args, &stdout, &stderr)
	const usage = "usage: poke jobs start -- <command> [args...] | poke jobs stop <id> | poke jobs list | poke jobs logs <id>\n"
	if code != 2 || stdout.Len() != 0 || stderr.String() != usage {
		t.Fatalf("jobs %v: exit %d, stdout %q, stderr %q", args, code, &stdout, &stderr)
	}
}

func TestRunJobsInspectionDoesNotStartDaemon(t *testing.T) {
	dir := filepath.Join(testRuntimeDir(t), "missing")
	cwd := t.TempDir()
	if got := requireJobCLI(t, dir, cwd, "list"); got != "" {
		t.Fatalf("list without daemon = %q", got)
	}
	if out, err := jobCLI(dir, cwd, "logs", "missing").CombinedOutput(); err == nil || !strings.Contains(string(out), "unavailable") {
		t.Fatalf("logs without daemon = %q, %v", out, err)
	}
	if _, err := os.Stat(dir); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("inspection created a runtime directory: %v", err)
	}
}

func TestRunJobsWorktreeAndSymlinkScope(t *testing.T) {
	git, err := exec.LookPath("git")
	if err != nil {
		t.Skip("git unavailable")
	}
	dir, base := testRuntimeDir(t), t.TempDir()
	repo, other, alias := filepath.Join(base, "repo"), filepath.Join(base, "other"), filepath.Join(base, "alias")
	runGit := func(args ...string) {
		t.Helper()
		if out, err := exec.Command(git, args...).CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}
	runGit("init", "-q", repo)
	runGit("-C", repo, "-c", "user.name=Poke", "-c", "user.email=poke@example.invalid", "-c", "commit.gpgsign=false",
		"commit", "--allow-empty", "-qm", "fixture")
	runGit("-C", repo, "worktree", "add", "--detach", "-q", other)
	sub := filepath.Join(repo, "sub")
	if err := os.Mkdir(sub, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(sub, alias); err != nil {
		t.Fatal(err)
	}
	id := requireJobCLI(t, dir, alias, "start", "--", "/bin/sh", "-c", `printf subdirectory; exec /bin/sleep 30`)
	t.Cleanup(func() { _, _ = jobCLI(dir, repo, "stop", id).CombinedOutput() })
	if got := requireJobCLI(t, dir, other, "list"); got != "" {
		t.Fatalf("linked worktree list = %q", got)
	}
	for _, op := range []string{"logs", "stop"} {
		if out, err := jobCLI(dir, other, op, id).CombinedOutput(); err == nil || !strings.Contains(string(out), "not found") {
			t.Fatalf("%s from linked worktree = %q, %v", op, out, err)
		}
	}
	if got := requireJobCLI(t, dir, repo, "list"); !strings.Contains(got, id) {
		t.Fatalf("worktree root list = %q", got)
	}
	waitUntil(t, 3*time.Second, func() bool {
		return requireJobCLI(t, dir, repo, "logs", id) == "subdirectory"
	})
	requireJobCLI(t, dir, repo, "stop", id)
	waitUntil(t, 4*time.Second, func() bool {
		_, err := os.Stat(filepath.Join(dir, "jobs.sock"))
		return errors.Is(err, os.ErrNotExist)
	})
}

func TestJobProject(t *testing.T) {
	base := t.TempDir()
	wantRoot, err := filepath.EvalSymlinks(base)
	if err != nil {
		t.Fatal(err)
	}
	sub := filepath.Join(base, "sub")
	if err := os.Mkdir(sub, 0o700); err != nil {
		t.Fatal(err)
	}
	if out, err := exec.Command("git", "-C", base, "init").CombinedOutput(); err != nil {
		if _, lookupErr := exec.LookPath("git"); lookupErr != nil {
			t.Skip("git unavailable")
		}
		t.Fatalf("git init: %v\n%s", err, out)
	}
	if got, err := jobProject(sub); err != nil || got != wantRoot {
		t.Fatalf("subproject = %q, want %q (%v)", got, wantRoot, err)
	}
}
