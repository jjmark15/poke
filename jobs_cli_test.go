package main

import (
	"bytes"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func TestRunJobsRequiresStartSeparator(t *testing.T) {
	var stdout, stderr bytes.Buffer
	code := runJobs(os.Args[0], testRuntimeDir(t), []string{"start", "/bin/sh"}, &stdout, &stderr)
	if code != 2 || stdout.Len() != 0 || !strings.Contains(stderr.String(), "usage:") {
		t.Fatalf("exit %d, stdout %q, stderr %q", code, &stdout, &stderr)
	}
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
