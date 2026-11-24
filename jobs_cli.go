package main

import (
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
)

func runJobs(binary, runtimeDir string, args []string, stdout, stderr io.Writer) int {
	fail := func(err error) int {
		fmt.Fprintf(stderr, "poke jobs: %v\n", err)
		return 1
	}
	if len(args) == 1 {
		switch args[0] {
		case "__watch":
			if err := runJobWatcher(binary, os.Stdin, stdout); err != nil {
				return fail(err)
			}
			return 0
		case "__keep":
			if err := runJobKeeper(os.Stdin, stdout); err != nil {
				return fail(err)
			}
			return 0
		}
	}
	if len(args) == 2 && args[0] == "__daemon" {
		if args[1] != runtimeDir {
			return fail(errors.New("invalid daemon runtime directory"))
		}
		if err := serveJobDaemon(binary, args[1], jobDaemonIdle); err != nil {
			return fail(err)
		}
		return 0
	}
	var req jobRequest
	switch {
	case len(args) >= 3 && args[0] == "start" && args[1] == "--":
		req.Op = "start"
	case len(args) == 2 && args[0] == "stop":
		req.Op, req.ID = "stop", args[1]
	default:
		fmt.Fprintln(stderr, "usage: poke jobs start -- <command> [args...] | poke jobs stop <id>")
		return 2
	}
	dir, err := os.Getwd()
	if err != nil {
		return fail(err)
	}
	req.Project, err = jobProject(dir)
	if err != nil {
		return fail(err)
	}
	if req.Op == "start" {
		path, err := exec.LookPath(args[2])
		if err != nil {
			return fail(err)
		}
		path, err = filepath.Abs(path)
		if err != nil {
			return fail(err)
		}
		req.Launch = &jobLaunch{Path: path, Args: args[3:], Dir: dir, Env: os.Environ()}
	}
	reply, err := callJobDaemon(binary, runtimeDir, req)
	if err != nil {
		return fail(err)
	}
	if req.Op == "start" {
		fmt.Fprintln(stdout, reply.ID)
	}
	return 0
}

func jobProject(dir string) (string, error) {
	canonical, err := filepath.EvalSymlinks(dir)
	if err != nil {
		return "", err
	}
	git, err := exec.LookPath("git")
	if errors.Is(err, exec.ErrNotFound) {
		return canonical, nil
	}
	if err != nil {
		return "", err
	}
	cmd := exec.Command(git, "-C", canonical, "rev-parse", "--show-toplevel")
	cmd.Env = append(os.Environ(), "LC_ALL=C")
	root, err := cmd.Output()
	if err == nil {
		return filepath.EvalSymlinks(strings.TrimSuffix(string(root), "\n"))
	}
	var exitErr *exec.ExitError
	if errors.As(err, &exitErr) {
		stderr := string(exitErr.Stderr)
		if strings.Contains(stderr, "not a git repository") || strings.Contains(stderr, "must be run in a work tree") {
			return canonical, nil
		}
		return "", fmt.Errorf("resolve Git worktree: %s", strings.TrimSpace(stderr))
	}
	return "", err
}
