package main

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func testRuntimeDir(t *testing.T) string {
	t.Helper()
	dir, err := os.MkdirTemp("/tmp", "poke-jobs-test-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := os.RemoveAll(dir); err != nil {
			t.Error(err)
		}
	})
	return dir
}

func jobCLI(dir, project string, args ...string) *exec.Cmd {
	cmd := exec.Command(os.Args[0], append([]string{"poke-test-jobs-cli", dir}, args...)...)
	cmd.Dir = project
	return cmd
}

func requireJobCLI(t *testing.T, dir, project string, args ...string) string {
	t.Helper()
	out, err := jobCLI(dir, project, args...).CombinedOutput()
	if err != nil {
		t.Fatalf("jobs %v: %v\n%s", args, err, out)
	}
	return strings.TrimSpace(string(out))
}

func TestJobDaemonStartStopAndIdle(t *testing.T) {
	dir, cwd, other := testRuntimeDir(t), t.TempDir(), t.TempDir()
	socket := filepath.Join(dir, "jobs.sock")
	if out, err := jobCLI(dir, cwd, "stop", "missing").CombinedOutput(); err == nil || !strings.Contains(string(out), "unavailable") {
		t.Fatalf("stop without daemon: %v\n%s", err, out)
	}
	if _, err := os.Stat(socket); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("stop created a daemon socket: %v", err)
	}

	cmd := jobCLI(dir, cwd, "start", "--", "/bin/sh", "-c", `(trap '' TERM; printf '%s\n' "$JOB_TEST_VALUE" > ready; exec /bin/sleep 20) & exit 0`)
	cmd.Env = append(os.Environ(), "JOB_TEST_VALUE=from-client")
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("start: %v\n%s", err, out)
	}
	id := strings.TrimSpace(string(out))
	if len(id) != 32 {
		t.Fatalf("start returned invalid ID %q", id)
	}
	cleanup := true
	t.Cleanup(func() {
		if cleanup {
			_, _ = jobCLI(dir, cwd, "stop", id).CombinedOutput()
		}
	})
	waitUntil(t, 3*time.Second, func() bool {
		data, err := os.ReadFile(filepath.Join(cwd, "ready"))
		return err == nil && string(data) == "from-client\n"
	})
	if fields := strings.Fields(requireJobCLI(t, dir, cwd, "list")); len(fields) != 6 || fields[3] != id || fields[4] != "running" || fields[5] != "-" {
		t.Fatalf("running job list = %q", fields)
	}
	if out, err := jobCLI(dir, other, "stop", id).CombinedOutput(); err == nil || !strings.Contains(string(out), "not found") {
		t.Fatalf("stop from another project: %v\n%s", err, out)
	}
	time.Sleep(time.Second)
	started := time.Now()
	requireJobCLI(t, dir, cwd, "stop", id)
	if fields := strings.Fields(requireJobCLI(t, dir, cwd, "list")); len(fields) != 6 || fields[3] != id || fields[4] != "exited" || fields[5] != "0" {
		t.Fatalf("leader exit status after stopping descendants = %q", fields)
	}
	if time.Since(started) < jobTermWait {
		t.Fatal("stop did not wait for graceful shutdown before escalating")
	}
	requireJobCLI(t, dir, cwd, "stop", id)
	cleanup = false
	waitUntil(t, 4*time.Second, func() bool {
		_, err := os.Stat(socket)
		return errors.Is(err, os.ErrNotExist)
	})
}

func TestJobDaemonLogsAndHistory(t *testing.T) {
	dir, cwd, other := testRuntimeDir(t), t.TempDir(), t.TempDir()
	active := requireJobCLI(t, dir, cwd, "start", "--", "/bin/sh", "-c", `printf 'out:'; printf 'err' >&2; exec /bin/sleep 60`)
	t.Cleanup(func() {
		_, _ = jobCLI(dir, cwd, "stop", active).CombinedOutput()
	})
	waitUntil(t, 3*time.Second, func() bool {
		return requireJobCLI(t, dir, cwd, "logs", active) == "out:err"
	})
	if got := requireJobCLI(t, dir, other, "list"); got != "" {
		t.Fatalf("other project list = %q", got)
	}
	if out, err := jobCLI(dir, other, "logs", active).CombinedOutput(); err == nil || !strings.Contains(string(out), "not found") {
		t.Fatalf("other project logs = %q, %v", out, err)
	}

	cmd := jobCLI(dir, other, "start", "--", "/bin/sh", "-c",
		`dd if=/dev/zero bs=1024 count=257 2>/dev/null; printf '\377%s\n' "$JOB_TEST_VALUE" >&2; printf '%s\n' "$PWD"; exit 23`)
	cmd.Env = append(cmd.Environ(), "JOB_TEST_VALUE=second-client")
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("start noisy job: %v\n%s", err, out)
	}
	noisy := strings.TrimSpace(string(out))
	waitUntil(t, 3*time.Second, func() bool {
		fields := strings.Fields(requireJobCLI(t, dir, other, "list"))
		return len(fields) == 6 && fields[3] == noisy && fields[4] == "exited" && fields[5] == "23"
	})
	var stderr bytes.Buffer
	cmd = jobCLI(dir, other, "logs", noisy)
	cmd.Stderr = &stderr
	out, err = cmd.Output()
	suffix := []byte("\xffsecond-client\n" + other + "\n")
	if err != nil || len(out) != jobLogLimit || !bytes.HasSuffix(out, suffix) ||
		bytes.Count(out[:len(out)-len(suffix)], []byte{0}) != len(out)-len(suffix) ||
		!strings.Contains(stderr.String(), "truncated") {
		t.Fatalf("truncated logs: %v, length %d, stderr %q", err, len(out), &stderr)
	}

	newest := ""
	for n := 0; n < jobHistoryLimit; n++ {
		newest = requireJobCLI(t, dir, cwd, "start", "--", "/bin/sh", "-c", "printf retained")
		req := jobRequest{Op: "list"}
		req.Project, err = jobProject(cwd)
		if err != nil {
			t.Fatal(err)
		}
		waitUntil(t, 3*time.Second, func() bool {
			reply, err := callJobDaemon(os.Args[0], dir, req)
			if err != nil {
				t.Fatal(err)
			}
			for _, job := range reply.Jobs {
				if job.ID == newest {
					return job.State == "exited"
				}
			}
			return false
		})
	}
	for _, op := range []string{"stop", "logs"} {
		if out, err := jobCLI(dir, other, op, noisy).CombinedOutput(); err == nil || !strings.Contains(string(out), "not found") {
			t.Fatalf("%s evicted job = %q, %v", op, out, err)
		}
	}
	if got := requireJobCLI(t, dir, cwd, "logs", newest); got != "retained" {
		t.Fatalf("newest logs = %q", got)
	}
	if list := requireJobCLI(t, dir, cwd, "list"); strings.Count(list, "\n") != jobHistoryLimit+1 || !strings.Contains(list, active) {
		t.Fatalf("list should show one active and %d completed jobs:\n%s", jobHistoryLimit, list)
	}
	requireJobCLI(t, dir, cwd, "stop", active)
	waitUntil(t, 4*time.Second, func() bool {
		_, err := os.Stat(filepath.Join(dir, "jobs.sock"))
		return errors.Is(err, os.ErrNotExist)
	})
}

func TestJobDaemonConcurrentStartupWithStaleSocket(t *testing.T) {
	dir, cwd := testRuntimeDir(t), t.TempDir()
	socket := filepath.Join(dir, "jobs.sock")
	stale, err := net.ListenUnix("unix", &net.UnixAddr{Name: socket, Net: "unix"})
	if err != nil {
		t.Fatal(err)
	}
	stale.SetUnlinkOnClose(false)
	if err := stale.Close(); err != nil {
		t.Fatal(err)
	}
	type result struct {
		out []byte
		err error
	}
	results := make(chan result, 2)
	for range 2 {
		go func() {
			out, err := jobCLI(dir, cwd, "start", "--", "/bin/sleep", "8").CombinedOutput()
			results <- result{out, err}
		}()
	}
	ids := make(map[string]bool)
	for range 2 {
		r := <-results
		if r.err != nil {
			t.Errorf("concurrent start: %v\n%s", r.err, r.out)
			continue
		}
		id := strings.TrimSpace(string(r.out))
		if ids[id] {
			t.Errorf("duplicate job ID: %s", id)
		}
		ids[id] = true
	}
	for id := range ids {
		requireJobCLI(t, dir, cwd, "stop", id)
	}
	waitUntil(t, 4*time.Second, func() bool {
		_, err := os.Stat(socket)
		return errors.Is(err, os.ErrNotExist)
	})
}

func TestJobDaemonClientDoesNotReplaceOrReplay(t *testing.T) {
	for _, mode := range []string{"mismatch", "lost-reply"} {
		t.Run(mode, func(t *testing.T) {
			dir := testRuntimeDir(t)
			socket := filepath.Join(dir, "jobs.sock")
			listener, err := net.ListenUnix("unix", &net.UnixAddr{Name: socket, Net: "unix"})
			if err != nil {
				t.Fatal(err)
			}
			defer listener.Close()
			requests := make(chan jobRequest, 1)
			go func() {
				conn, err := listener.AcceptUnix()
				if err != nil {
					return
				}
				defer conn.Close()
				var req jobRequest
				err = json.NewDecoder(bufio.NewReader(conn)).Decode(&req)
				if err != nil {
					return
				}
				requests <- req
				if mode == "mismatch" {
					_ = json.NewEncoder(conn).Encode(jobReply{Version: jobVersion + 1})
				}
			}()
			_, err = callJobDaemon(os.Args[0], dir, jobRequest{Op: "start"})
			expected := "outcome unknown"
			if mode == "mismatch" {
				expected = "incompatible"
			}
			if err == nil || !strings.Contains(err.Error(), expected) {
				t.Fatalf("start = %v, want %q", err, expected)
			}
			select {
			case req := <-requests:
				if req.Version != jobVersion || req.Op != "start" {
					t.Fatalf("received %#v", req)
				}
			default:
				t.Fatal("server did not receive launch request")
			}
			_ = listener.SetDeadline(time.Now().Add(50 * time.Millisecond))
			if conn, err := listener.AcceptUnix(); !errors.Is(err, os.ErrDeadlineExceeded) {
				if conn != nil {
					_ = conn.Close()
				}
				t.Fatalf("client attempted a second connection: %v", err)
			}
		})
	}
}

func TestJobDaemonDoesNotAdoptAfterCrash(t *testing.T) {
	dir, cwd := testRuntimeDir(t), t.TempDir()
	socket := filepath.Join(dir, "jobs.sock")
	daemon := exec.Command(os.Args[0], "jobs", "__daemon", dir)
	if err := daemon.Start(); err != nil {
		t.Fatal(err)
	}
	stopped := false
	defer func() {
		if !stopped {
			_ = daemon.Process.Kill()
			_ = daemon.Wait()
		}
	}()
	waitUntil(t, 4*time.Second, func() bool {
		_, err := os.Stat(socket)
		return err == nil
	})
	old := requireJobCLI(t, dir, cwd, "start", "--", "/bin/sleep", "3")
	if err := daemon.Process.Kill(); err != nil {
		t.Fatal(err)
	}
	_ = daemon.Wait()
	stopped = true

	newID := requireJobCLI(t, dir, cwd, "start", "--", "/bin/sleep", "8")
	if out, err := jobCLI(dir, cwd, "stop", old).CombinedOutput(); err == nil || !strings.Contains(string(out), "not found") {
		t.Errorf("stop job from crashed daemon = %v\n%s", err, out)
	}
	requireJobCLI(t, dir, cwd, "stop", newID)
	waitUntil(t, 5*time.Second, func() bool {
		_, err := os.Stat(socket)
		return errors.Is(err, os.ErrNotExist)
	})
}
