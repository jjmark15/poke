package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"sync"
	"syscall"
	"time"
)

const (
	jobTermWait    = 5 * time.Second
	jobConfirmWait = 2 * time.Second
	jobProbeEvery  = 50 * time.Millisecond
)

type jobLaunch struct {
	Path string
	Args []string
	Dir  string
	Env  []string
}

type jobEvent struct {
	Kind  string
	Error string   `json:",omitempty"`
	Exit  *jobExit `json:",omitempty"`
}

type jobExit struct {
	Code   int
	Signal string `json:",omitempty"`
}

type managedJob struct {
	input     io.WriteCloser
	done      chan struct{}
	uncertain chan error
	exitErr   error
	exit      *jobExit
	output    *jobOutput
	stopMu    sync.Mutex
}

func launchManagedJob(binary string, launch jobLaunch) (*managedJob, error) {
	cmd := exec.Command(binary, "jobs", "__watch")
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	input, err := cmd.StdinPipe()
	if err != nil {
		return nil, err
	}
	defer func() {
		if input != nil {
			_ = input.Close()
		}
	}()
	output, err := cmd.StdoutPipe()
	if err != nil {
		return nil, err
	}
	capture, err := captureJobOutput()
	if err != nil {
		_ = output.Close()
		return nil, err
	}
	cmd.ExtraFiles = []*os.File{capture.writer}
	if err := cmd.Start(); err != nil {
		_ = output.Close()
		capture.finish()
		return nil, err
	}
	abort := func(err error) (*managedJob, error) {
		_ = input.Close()
		capture.finish()
		_ = cmd.Wait()
		return nil, err
	}
	if err := json.NewEncoder(input).Encode(launch); err != nil {
		return abort(fmt.Errorf("send job launch; outcome unknown: %w", err))
	}
	dec := json.NewDecoder(output)
	var event jobEvent
	if err := dec.Decode(&event); err != nil {
		return abort(fmt.Errorf("read job launch; outcome unknown: %w", err))
	}
	if event.Kind != "started" {
		return abort(fmt.Errorf("start job: %s", event.Error))
	}
	job := &managedJob{
		input: input, done: make(chan struct{}), uncertain: make(chan error, 1),
		output: capture,
	}
	input = nil
	go job.readEvents(cmd, dec)
	return job, nil
}

func (j *managedJob) readEvents(cmd *exec.Cmd, dec *json.Decoder) {
	defer cmd.Wait()
	defer j.input.Close()
	defer close(j.done)
	defer j.output.finish()
	for {
		var event jobEvent
		if err := dec.Decode(&event); err != nil {
			j.exitErr = fmt.Errorf("job watcher disconnected; termination not confirmed: %w", err)
			return
		}
		switch event.Kind {
		case "gone":
			j.exit = event.Exit
			return
		case "uncertain":
			j.uncertain <- errors.New(event.Error)
		default:
			j.exitErr = fmt.Errorf("unexpected job watcher event %q; termination not confirmed", event.Kind)
			return
		}
	}
}

func (j *managedJob) stop() error {
	j.stopMu.Lock()
	defer j.stopMu.Unlock()
	select {
	case <-j.done:
		return j.exitErr
	default:
	}
	if _, err := io.WriteString(j.input, "true\n"); err != nil {
		<-j.done
		return j.exitErr
	}
	select {
	case <-j.done:
		return j.exitErr
	case err := <-j.uncertain:
		return err
	}
}

func runJobWatcher(binary string, input io.Reader, output io.Writer, logs *os.File) error {
	defer logs.Close()
	dec, enc := json.NewDecoder(input), json.NewEncoder(output)
	var launch jobLaunch
	if err := dec.Decode(&launch); err != nil {
		return err
	}
	if syscall.Getpgrp() != os.Getpid() {
		return enc.Encode(jobEvent{Kind: "error", Error: "watcher is not in its private process group"})
	}
	keeper := exec.Command(binary, "jobs", "__keep")
	keeper.ExtraFiles = []*os.File{logs}
	keeper.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	keeperInput, err := keeper.StdinPipe()
	if err != nil {
		return enc.Encode(jobEvent{Kind: "error", Error: err.Error()})
	}
	defer keeperInput.Close()
	keeperOutput, err := keeper.StdoutPipe()
	if err != nil {
		return enc.Encode(jobEvent{Kind: "error", Error: err.Error()})
	}
	defer keeperOutput.Close()
	if err := keeper.Start(); err != nil {
		return enc.Encode(jobEvent{Kind: "error", Error: err.Error()})
	}
	_ = logs.Close()
	id := keeper.Process.Pid
	if err := json.NewEncoder(keeperInput).Encode(launch); err != nil {
		_ = keeperInput.Close()
		return abortJobLaunch(keeper, enc, err)
	}
	_ = keeperInput.Close()
	var event jobEvent
	keeperEvents := json.NewDecoder(keeperOutput)
	if err := keeperEvents.Decode(&event); err != nil {
		return abortJobLaunch(keeper, enc, fmt.Errorf("read keeper startup; launch outcome unknown: %w", err))
	}
	if event.Kind != "started" {
		return abortJobLaunch(keeper, enc, errors.New(event.Error))
	}
	if err := enc.Encode(event); err != nil {
		return err
	}
	defer keeper.Process.Release()

	requests := make(chan bool, 1)
	watcherDone := make(chan struct{})
	defer close(watcherDone)
	go func() {
		defer close(requests)
		for {
			var stop bool
			if err := dec.Decode(&stop); err != nil || !stop {
				return
			}
			select {
			case requests <- stop:
			case <-watcherDone:
				return
			}
		}
	}()

	gone := func() error {
		var status jobEvent
		_ = keeperEvents.Decode(&status)
		// Reap only after the last numeric group operation.
		_ = keeper.Wait()
		return enc.Encode(jobEvent{Kind: "gone", Exit: status.Exit})
	}
	ticker := time.NewTicker(jobProbeEvery)
	defer ticker.Stop()
	for {
		if groupIsGone(id) {
			return gone()
		}
		select {
		case _, ok := <-requests:
			if !ok {
				return nil
			}
			if err := stopJobGroup(id, jobTermWait, jobConfirmWait); err != nil {
				if err := enc.Encode(jobEvent{Kind: "uncertain", Error: err.Error()}); err != nil {
					return err
				}
			} else {
				return gone()
			}
		case <-ticker.C:
		}
	}
}

func abortJobLaunch(keeper *exec.Cmd, enc *json.Encoder, cause error) error {
	_ = syscall.Kill(-keeper.Process.Pid, syscall.SIGKILL)
	_ = keeper.Wait()
	return enc.Encode(jobEvent{Kind: "error", Error: cause.Error()})
}

func runJobKeeper(input io.Reader, output io.Writer, logs *os.File) error {
	defer logs.Close()
	enc := json.NewEncoder(output)
	var launch jobLaunch
	if err := json.NewDecoder(input).Decode(&launch); err != nil {
		return err
	}
	if syscall.Getpgrp() != os.Getpid() || !filepath.IsAbs(launch.Path) || !filepath.IsAbs(launch.Dir) {
		return enc.Encode(jobEvent{Kind: "error", Error: "invalid job launch or keeper process group"})
	}
	watcher := os.Getppid()
	cmd := exec.Command(launch.Path, launch.Args...)
	cmd.Env, cmd.Dir = append([]string{}, launch.Env...), launch.Dir
	cmd.Stdout, cmd.Stderr = logs, logs
	if err := cmd.Start(); err != nil {
		return enc.Encode(jobEvent{Kind: "error", Error: err.Error()})
	}
	_ = logs.Close()
	if err := syscall.Setpgid(0, watcher); err != nil {
		return enc.Encode(jobEvent{Kind: "error", Error: fmt.Sprintf("could not reserve job group; launch outcome unknown: %v", err)})
	}
	err := enc.Encode(jobEvent{Kind: "started"})
	_ = cmd.Wait()
	if err != nil || cmd.ProcessState == nil {
		return err
	}
	exit := &jobExit{Code: cmd.ProcessState.ExitCode()}
	if status, ok := cmd.ProcessState.Sys().(syscall.WaitStatus); ok && status.Signaled() {
		exit.Signal = status.Signal().String()
	}
	return enc.Encode(jobEvent{Kind: "exit", Exit: exit})
}

func groupIsGone(id int) bool {
	return errors.Is(syscall.Kill(-id, 0), syscall.ESRCH)
}

func stopJobGroup(id int, grace, confirmation time.Duration) error {
	for _, step := range []struct {
		sig  syscall.Signal
		wait time.Duration
	}{{syscall.SIGTERM, grace}, {syscall.SIGKILL, confirmation}} {
		err := syscall.Kill(-id, step.sig)
		if errors.Is(err, syscall.ESRCH) {
			return nil
		}
		if err != nil && !errors.Is(err, syscall.EPERM) {
			return fmt.Errorf("job group termination not confirmed: %w", err)
		}
		deadline := time.Now().Add(step.wait)
		for {
			if groupIsGone(id) {
				return nil
			}
			remaining := time.Until(deadline)
			if remaining <= 0 {
				break
			}
			time.Sleep(min(remaining, jobProbeEvery))
		}
	}
	return errors.New("job group termination not confirmed before deadline")
}
