package main

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"sync"
	"syscall"
	"time"
)

const (
	jobVersion = 1
	jobRPCWait = 15 * time.Second
)

var jobDaemonIdle = 10 * time.Minute

type jobRequest struct {
	Version int
	Op      string
	Project string
	ID      string     `json:",omitempty"`
	Launch  *jobLaunch `json:",omitempty"`
}

type jobReply struct {
	Version int
	ID      string `json:",omitempty"`
	Error   string `json:",omitempty"`
}

type daemonJob struct {
	project string
	job     *managedJob
}

type jobDaemon struct {
	binary   string
	mu       sync.Mutex
	jobs     map[string]daemonJob
	active   int
	requests int
	last     time.Time
}

func defaultJobRuntimeDir() string {
	return fmt.Sprintf("/tmp/poke-%d", os.Getuid())
}

func jobRuntimeDir(dir string, create bool) error {
	if create {
		if err := os.Mkdir(dir, 0o700); err != nil && !errors.Is(err, os.ErrExist) {
			return err
		}
	}
	info, err := os.Lstat(dir)
	if err != nil {
		return err
	}
	stat, ok := info.Sys().(*syscall.Stat_t)
	if !ok || !info.IsDir() || info.Mode().Perm() != 0o700 || int(stat.Uid) != os.Getuid() {
		return fmt.Errorf("job runtime directory is not private: %s", dir)
	}
	return nil
}

func callJobDaemon(binary, dir string, req jobRequest) (jobReply, error) {
	start := req.Op == "start"
	missing := errors.New("job unavailable: daemon is not running")
	if err := jobRuntimeDir(dir, start); err != nil {
		if !start && errors.Is(err, os.ErrNotExist) {
			return jobReply{}, missing
		}
		return jobReply{}, err
	}
	socket := filepath.Join(dir, "jobs.sock")
	connect := func() (net.Conn, error) { return net.DialTimeout("unix", socket, 250*time.Millisecond) }
	conn, err := connect()
	if errors.Is(err, syscall.ENOENT) || errors.Is(err, syscall.ECONNREFUSED) {
		if !start {
			return jobReply{}, missing
		}
		cmd := exec.Command(binary, "jobs", "__daemon", dir)
		cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
		if err := cmd.Start(); err != nil {
			return jobReply{}, fmt.Errorf("start job daemon: %w", err)
		}
		_ = cmd.Process.Release()
		deadline := time.Now().Add(4 * time.Second)
		for time.Now().Before(deadline) {
			conn, err = connect()
			if err == nil || !(errors.Is(err, syscall.ENOENT) || errors.Is(err, syscall.ECONNREFUSED)) {
				break
			}
			time.Sleep(20 * time.Millisecond)
		}
	}
	if err != nil {
		return jobReply{}, fmt.Errorf("connect to job daemon: %w", err)
	}
	defer conn.Close()
	_ = conn.SetDeadline(time.Now().Add(jobRPCWait))
	req.Version = jobVersion
	if err := json.NewEncoder(conn).Encode(req); err != nil {
		if start {
			return jobReply{}, fmt.Errorf("send launch; outcome unknown: %w", err)
		}
		return jobReply{}, err
	}
	var reply jobReply
	if err := json.NewDecoder(conn).Decode(&reply); err != nil {
		if start {
			return jobReply{}, fmt.Errorf("read launch reply; outcome unknown: %w", err)
		}
		return jobReply{}, fmt.Errorf("read stop reply; termination not confirmed: %w", err)
	}
	if reply.Version != jobVersion {
		return jobReply{}, errors.New("incompatible job daemon; live daemon was not replaced")
	}
	if reply.Error != "" {
		return jobReply{}, errors.New(reply.Error)
	}
	return reply, nil
}

func serveJobDaemon(binary, dir string, idle time.Duration) error {
	if err := jobRuntimeDir(dir, true); err != nil {
		return err
	}
	fd, err := syscall.Open(filepath.Join(dir, "daemon.lock"), syscall.O_CREAT|syscall.O_RDWR|syscall.O_NOFOLLOW|syscall.O_CLOEXEC, 0o600)
	if err != nil {
		return err
	}
	defer syscall.Close(fd)
	err = syscall.Flock(fd, syscall.LOCK_EX|syscall.LOCK_NB)
	if errors.Is(err, syscall.EWOULDBLOCK) {
		return nil
	}
	if err != nil {
		return err
	}
	socket := filepath.Join(dir, "jobs.sock")
	if info, err := os.Lstat(socket); err == nil {
		if info.Mode()&os.ModeSocket == 0 {
			return fmt.Errorf("job socket path is not a socket: %s", socket)
		}
		if err := os.Remove(socket); err != nil {
			return err
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	listener, err := net.ListenUnix("unix", &net.UnixAddr{Name: socket, Net: "unix"})
	if err != nil {
		return err
	}
	defer listener.Close()
	d := &jobDaemon{binary: binary, jobs: make(map[string]daemonJob), last: time.Now()}
	for {
		_ = listener.SetDeadline(time.Now().Add(min(idle, 100*time.Millisecond)))
		conn, err := listener.AcceptUnix()
		if errors.Is(err, os.ErrDeadlineExceeded) {
			d.mu.Lock()
			expired := d.requests == 0 && d.active == 0 && time.Since(d.last) >= idle
			d.mu.Unlock()
			if expired {
				return nil
			}
			continue
		}
		if err != nil {
			return err
		}
		d.mu.Lock()
		d.requests++
		d.mu.Unlock()
		go func() {
			defer conn.Close()
			defer func() {
				d.mu.Lock()
				d.requests--
				d.last = time.Now()
				d.mu.Unlock()
			}()
			_ = conn.SetDeadline(time.Now().Add(jobRPCWait))
			var req jobRequest
			if err := json.NewDecoder(io.LimitReader(conn, 8<<20)).Decode(&req); err != nil {
				return
			}
			_ = json.NewEncoder(conn).Encode(d.handle(req))
		}()
	}
}

func (d *jobDaemon) handle(req jobRequest) jobReply {
	reply := jobReply{Version: jobVersion}
	fail := func(err error) jobReply {
		reply.Error = err.Error()
		return reply
	}
	if req.Version != jobVersion {
		return fail(errors.New("incompatible job daemon protocol"))
	}
	if !filepath.IsAbs(req.Project) {
		return fail(errors.New("invalid job project"))
	}
	switch req.Op {
	case "start":
		if req.Launch == nil {
			return fail(errors.New("missing job launch"))
		}
		var id [16]byte
		if _, err := rand.Read(id[:]); err != nil {
			return fail(err)
		}
		name := hex.EncodeToString(id[:])
		job, err := launchManagedJob(d.binary, *req.Launch)
		if err != nil {
			return fail(err)
		}
		d.mu.Lock()
		d.jobs[name] = daemonJob{project: req.Project, job: job}
		d.active++
		d.mu.Unlock()
		go func() {
			<-job.done
			d.mu.Lock()
			d.active--
			d.last = time.Now()
			d.mu.Unlock()
		}()
		reply.ID = name
	case "stop":
		d.mu.Lock()
		entry, ok := d.jobs[req.ID]
		d.mu.Unlock()
		if !ok || entry.project != req.Project {
			return fail(errors.New("job not found"))
		}
		if err := entry.job.stop(); err != nil {
			return fail(err)
		}
	default:
		return fail(errors.New("unknown job operation"))
	}
	return reply
}
