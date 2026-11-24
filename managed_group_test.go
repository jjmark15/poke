package main

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"runtime"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

func TestManagedGroupKeeperOutsideGroup(t *testing.T) {
	for _, scenario := range []string{"natural-exit", "surviving-descendant", "exited-keeper"} {
		t.Run(scenario, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 12*time.Second)
			defer cancel()
			watcher := exec.CommandContext(ctx, os.Args[0], "poke-test-group-watcher", scenario)
			watcher.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
			watcher.WaitDelay = time.Second
			if out, err := watcher.CombinedOutput(); err != nil {
				t.Fatalf("watcher: %v\n%s", err, out)
			}
		})
	}
}

func runGroupFixture(run func(string) error, scenario string) int {
	if err := run(scenario); err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	return 0
}

func runGroupWatcherFixture(scenario string) error {
	unrelated := exec.Command("/bin/sleep", "30")
	unrelated.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	if err := unrelated.Start(); err != nil {
		return err
	}
	defer func() {
		_ = unrelated.Process.Kill()
		_ = unrelated.Wait()
	}()

	keeper := exec.Command(os.Args[0], "poke-test-group-keeper", scenario)
	keeper.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	input, err := keeper.StdinPipe()
	if err != nil {
		return err
	}
	defer input.Close()
	output, err := keeper.StdoutPipe()
	if err != nil {
		return err
	}
	defer output.Close()
	keeper.Stderr = os.Stderr
	if err := keeper.Start(); err != nil {
		return err
	}
	id := keeper.Process.Pid
	// The only Wait is here, after the last group operation.
	defer func() {
		_ = syscall.Kill(-id, syscall.SIGKILL)
		_ = input.Close()
		_ = keeper.Wait()
	}()

	lines := bufio.NewScanner(output)
	moved, exited, ready := false, false, false
	for !(moved && exited && (ready || scenario == "natural-exit")) && lines.Scan() {
		switch lines.Text() {
		case "moved":
			moved = true
		case "reaped command":
			exited = true
		case "descendant ready":
			ready = true
		default:
			return fmt.Errorf("unexpected keeper output: %q", lines.Text())
		}
	}
	if !(moved && exited && (ready || scenario == "natural-exit")) {
		return fmt.Errorf("incomplete keeper handshake: %v", lines.Err())
	}
	if scenario == "exited-keeper" {
		deadline := time.Now().Add(3 * time.Second)
		for !fixtureLeaderIsZombie(id) {
			if time.Now().After(deadline) {
				return errors.New("keeper did not exit")
			}
			time.Sleep(10 * time.Millisecond)
		}
	}
	if scenario != "natural-exit" {
		if err := syscall.Kill(-id, syscall.SIGTERM); err != nil {
			return fmt.Errorf("TERM after original command exited: %w", err)
		}
		if err := syscall.Kill(-id, 0); err != nil {
			return fmt.Errorf("TERM-resistant group became unreachable: %w", err)
		}
		if err := syscall.Kill(-id, syscall.SIGKILL); err != nil {
			return fmt.Errorf("KILL after original command exited: %w", err)
		}
	}
	deadline := time.Now().Add(4 * time.Second)
	for {
		err := syscall.Kill(-id, 0)
		if errors.Is(err, syscall.ESRCH) {
			break
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("reserved group did not disappear: %v", err)
		}
		time.Sleep(10 * time.Millisecond)
	}
	if err := syscall.Kill(id, 0); err != nil {
		return fmt.Errorf("keeper PID no longer reserved: %w", err)
	}
	if fixtureLeaderIsZombie(unrelated.Process.Pid) {
		return errors.New("unrelated session was stopped")
	}
	return nil
}

func runGroupKeeperFixture(scenario string) error {
	script := "exit 0"
	if scenario != "natural-exit" {
		script = `(trap '' TERM; printf 'descendant ready\n'; exec /bin/sleep 30) & exit 0`
	}
	command := exec.Command("/bin/sh", "-c", script)
	command.Stdout = os.Stdout
	command.Stderr = os.Stderr
	if err := command.Start(); err != nil {
		return err
	}
	if err := syscall.Setpgid(0, os.Getppid()); err != nil {
		return fmt.Errorf("move keeper to the session leader's group: %w", err)
	}
	fmt.Println("moved")
	if err := command.Wait(); err != nil {
		return err
	}
	fmt.Println("reaped command")
	if scenario != "exited-keeper" {
		_, err := io.Copy(io.Discard, os.Stdin)
		return err
	}
	return nil
}

func fixtureLeaderIsZombie(pid int) bool {
	if runtime.GOOS == "linux" {
		stat, err := os.ReadFile("/proc/" + strconv.Itoa(pid) + "/stat")
		_, state, ok := strings.Cut(string(stat), ") ")
		return err == nil && ok && strings.HasPrefix(state, "Z ")
	}
	out, err := exec.Command("ps", "-o", "stat=", "-p", strconv.Itoa(pid)).Output()
	return err == nil && strings.HasPrefix(strings.TrimSpace(string(out)), "Z")
}

func TestManagedGroupOutlivesCommandLeader(t *testing.T) {
	reader, writer, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer reader.Close()
	defer writer.Close()

	cmd := exec.Command("/bin/sh", "-c", "/bin/sleep 60 &")
	cmd.Stdout = writer
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	leader := cmd.Process.Pid
	t.Cleanup(func() {
		_ = syscall.Kill(-leader, syscall.SIGKILL)
		_ = cmd.Wait()
	})
	if err := writer.Close(); err != nil {
		t.Fatal(err)
	}

	// Leave the leader unreaped so its PID cannot be reused while signaling.
	waitUntil(t, 3*time.Second, func() bool {
		return fixtureLeaderIsZombie(leader)
	})
	if err := syscall.Kill(-leader, 0); err != nil {
		t.Fatalf("group probe with a surviving member: %v", err)
	}
	if err := syscall.Kill(-leader, syscall.SIGKILL); err != nil {
		t.Fatalf("signal surviving group member: %v", err)
	}

	if err := reader.SetReadDeadline(time.Now().Add(3 * time.Second)); err != nil {
		t.Fatal(err)
	}
	var buf [1]byte
	if _, err := reader.Read(buf[:]); !errors.Is(err, io.EOF) {
		t.Fatalf("surviving member did not close its inherited descriptor: %v", err)
	}
	t.Logf("group probe after the member exited, before reaping the leader: %v", syscall.Kill(-leader, 0))
}
