package main

import (
	"bytes"
	"os"
	"syscall"
	"testing"
	"time"
)

func TestJobLogTail(t *testing.T) {
	var tail jobLogTail
	var all []byte
	for _, size := range []int{jobLogLimit - 2, 2, 1, 20, jobLogLimit - 1, jobLogLimit + 3, 5} {
		chunk := make([]byte, size)
		for i := range chunk {
			chunk[i] = byte((len(all) + i) % 251)
		}
		all = append(all, chunk...)
		if n, err := tail.Write(chunk); err != nil || n != size {
			t.Fatalf("Write = %d, %v; want %d, nil", n, err, size)
		}
		got := tail.snapshot()
		if !bytes.Equal(got.Output, all[max(0, len(all)-jobLogLimit):]) || got.Truncated != (len(all) > jobLogLimit) {
			t.Fatalf("incorrect snapshot after %d bytes: len=%d truncated=%v", len(all), len(got.Output), got.Truncated)
		}
	}
}

func TestJobOutputFinishDrainsWithoutWaitingForInheritedWriter(t *testing.T) {
	output, err := captureJobOutput()
	if err != nil {
		t.Fatal(err)
	}
	fd, err := syscall.Dup(int(output.writer.Fd()))
	if err != nil {
		output.finish()
		t.Fatal(err)
	}
	inherited := os.NewFile(uintptr(fd), "inherited output")
	defer inherited.Close()
	if _, err := inherited.WriteString("queued output"); err != nil {
		output.finish()
		t.Fatal(err)
	}
	finished := make(chan struct{})
	go func() {
		output.finish()
		close(finished)
	}()
	select {
	case <-finished:
	case <-time.After(3 * time.Second):
		t.Fatal("capture waited for the inherited writer to close")
	}
	if got := string(output.tail.snapshot().Output); got != "queued output" {
		t.Fatalf("captured %q", got)
	}
}
