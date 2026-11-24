package main

import (
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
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
			if err := runJobWatcher(binary, os.Stdin, stdout, inheritedJobOutput()); err != nil {
				return fail(err)
			}
			return 0
		case "__keep":
			if err := runJobKeeper(os.Stdin, stdout, inheritedJobOutput()); err != nil {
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
	if len(args) > 0 && args[0] == "mcp" {
		workdir, allowStart, err := parseJobsMCPArgs(args[1:])
		if err != nil {
			if !errors.Is(err, flag.ErrHelp) {
				fmt.Fprintf(stderr, "poke jobs mcp: %v\n", err)
			}
			fmt.Fprintln(stderr, "usage: poke jobs mcp --workdir <absolute-path> [--allow-start]")
			if errors.Is(err, flag.ErrHelp) {
				return 0
			}
			return 2
		}
		if err := runJobsMCP(binary, runtimeDir, workdir, allowStart); err != nil {
			return fail(err)
		}
		return 0
	}
	var req jobRequest
	switch {
	case len(args) >= 3 && args[0] == "start" && args[1] == "--":
		req.Op = "start"
	case len(args) == 2 && (args[0] == "stop" || args[0] == "logs"):
		req.Op, req.ID = args[0], args[1]
	case len(args) == 1 && args[0] == "list":
		req.Op = "list"
	default:
		fmt.Fprintln(stderr, "usage: poke jobs start -- <command> [args...] | poke jobs stop <id> | poke jobs list | poke jobs logs <id> | poke jobs mcp --workdir <absolute-path> [--allow-start]")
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
		req.Launch, err = resolveJobLaunch(dir, os.Environ(), args[2], args[3:])
		if err != nil {
			return fail(err)
		}
	}
	reply, err := callJobDaemon(binary, runtimeDir, req)
	if err != nil {
		return fail(err)
	}
	switch req.Op {
	case "start":
		fmt.Fprintln(stdout, reply.ID)
	case "list":
		if len(reply.Jobs) == 0 {
			return 0
		}
		if _, err := fmt.Fprintf(stdout, "%-32s  %-11s  %s\n", "ID", "STATE", "EXIT"); err != nil {
			return fail(err)
		}
		for _, job := range reply.Jobs {
			exit := "-"
			if job.Exit != nil {
				exit = job.Exit.Signal
				if exit == "" {
					exit = strconv.Itoa(job.Exit.Code)
				}
			}
			if _, err := fmt.Fprintf(stdout, "%-32s  %-11s  %s\n", job.ID, job.State, exit); err != nil {
				return fail(err)
			}
		}
	case "logs":
		if reply.Logs == nil {
			return fail(errors.New("missing job logs reply"))
		}
		if reply.Logs.Truncated {
			fmt.Fprintln(stderr, "poke jobs: output truncated; showing the last 256 KiB")
		}
		if _, err := stdout.Write(reply.Logs.Output); err != nil {
			return fail(err)
		}
	}
	return 0
}

func resolveJobLaunch(dir string, env []string, command string, args []string) (*jobLaunch, error) {
	path, err := exec.LookPath(command)
	if err != nil {
		return nil, err
	}
	path, err = filepath.Abs(path)
	if err != nil {
		return nil, err
	}
	return &jobLaunch{Path: path, Args: args, Dir: dir, Env: env}, nil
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
