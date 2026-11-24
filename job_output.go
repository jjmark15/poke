package main

import (
	"io"
	"os"
	"sync"
	"syscall"
)

const (
	jobLogLimit = 256 << 10
	jobOutputFD = 3 // First exec.Cmd.ExtraFiles descriptor.
)

type jobLogs struct {
	Output    []byte
	Truncated bool
}

type jobLogTail struct {
	mu        sync.Mutex
	data      []byte
	next      int
	truncated bool
}

func (t *jobLogTail) Write(p []byte) (int, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	n := len(p)
	if n >= jobLogLimit {
		t.truncated = t.truncated || len(t.data) != 0 || n > jobLogLimit
		t.data = append(t.data[:0], p[n-jobLogLimit:]...)
		t.next = 0
		return n, nil
	}
	count := min(n, jobLogLimit-len(t.data))
	t.data = append(t.data, p[:count]...)
	p = p[count:]
	if len(p) > 0 {
		t.truncated = true
		count = copy(t.data[t.next:], p)
		copy(t.data, p[count:])
		t.next = (t.next + len(p)) % jobLogLimit
	}
	return n, nil
}

func (t *jobLogTail) snapshot() jobLogs {
	t.mu.Lock()
	defer t.mu.Unlock()
	output := make([]byte, 0, len(t.data))
	output = append(output, t.data[t.next:]...)
	output = append(output, t.data[:t.next]...)
	return jobLogs{Output: output, Truncated: t.truncated}
}

type jobOutput struct {
	tail   jobLogTail
	writer *os.File
	done   chan struct{}
}

func inheritedJobOutput() *os.File {
	syscall.CloseOnExec(jobOutputFD)
	return os.NewFile(jobOutputFD, "job output")
}

func captureJobOutput() (*jobOutput, error) {
	syscall.ForkLock.RLock()
	fds, err := syscall.Socketpair(syscall.AF_UNIX, syscall.SOCK_STREAM, 0)
	if err == nil {
		syscall.CloseOnExec(fds[0])
		syscall.CloseOnExec(fds[1])
	}
	syscall.ForkLock.RUnlock()
	if err != nil {
		return nil, err
	}
	reader := os.NewFile(uintptr(fds[0]), "job output reader")
	output := &jobOutput{
		writer: os.NewFile(uintptr(fds[1]), "job output writer"),
		done:   make(chan struct{}),
	}
	go func() {
		defer close(output.done)
		defer reader.Close()
		_, _ = io.Copy(&output.tail, reader)
	}()
	return output, nil
}

func (o *jobOutput) finish() {
	// Stop all inherited writers, but drain queued bytes even if a detached child kept its fd.
	for syscall.Shutdown(int(o.writer.Fd()), syscall.SHUT_WR) == syscall.EINTR {
	}
	_ = o.writer.Close()
	<-o.done
}
