package main

import (
	"os"
	"os/exec"
	"strings"
	"syscall"
	"testing"
	"time"
)

func TestLaunchManagedJobStartFailure(t *testing.T) {
	_, err := launchManagedJob(os.Args[0], jobLaunch{
		Path: "/nonexistent/poke-job-test", Dir: t.TempDir(), Env: os.Environ(),
	})
	if err == nil || !strings.Contains(err.Error(), "start job") {
		t.Fatalf("start = %v, want launch error", err)
	}
}

func TestLaunchManagedJobReportsSignalAndFinalOutput(t *testing.T) {
	job, err := launchManagedJob(os.Args[0], jobLaunch{
		Path: "/bin/sh", Args: []string{"-c", `test ! -e /dev/fd/3 || exit 99; trap 'printf stopped >&2; kill -KILL $$' TERM; printf ready; while :; do :; done`},
		Dir: t.TempDir(), Env: os.Environ(),
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = job.stop() })
	waitUntil(t, 3*time.Second, func() bool {
		return string(job.output.tail.snapshot().Output) == "ready"
	})
	if err := job.stop(); err != nil {
		t.Fatal(err)
	}
	if job.exit == nil || job.exit.Code != -1 || job.exit.Signal != syscall.SIGKILL.String() {
		t.Fatalf("exit status = %#v", job.exit)
	}
	if got := string(job.output.tail.snapshot().Output); got != "readystopped" {
		t.Fatalf("captured %q", got)
	}
}

func TestStopJobGroupDoesNotConfirmUnreapedGroup(t *testing.T) {
	cmd := exec.Command("/bin/sleep", "10")
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() {
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
	}()
	if err := stopJobGroup(cmd.Process.Pid, 20*time.Millisecond, 20*time.Millisecond); err == nil {
		t.Fatal("confirmed absence while the group leader was still unreaped")
	}
}
