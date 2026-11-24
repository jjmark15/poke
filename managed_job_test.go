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
