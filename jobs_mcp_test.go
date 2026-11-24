package main

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

func connectJobsMCP(t *testing.T, ctx context.Context, runtimeDir, cwd, workdir string, allowStart bool) (*mcp.ClientSession, func()) {
	t.Helper()
	args := []string{"mcp", "--workdir", workdir}
	if allowStart {
		args = append(args, "--allow-start")
	}
	cmd := jobCLI(runtimeDir, cwd, args...)
	cmd.Env = append(cmd.Environ(), "POKE_MCP_TEST_VALUE=adapter")
	cmd.Stderr = os.Stderr
	client := mcp.NewClient(&mcp.Implementation{Name: "poke-integration-test"}, nil)
	session, err := client.Connect(ctx, &mcp.CommandTransport{Command: cmd}, nil)
	if err != nil {
		t.Fatal(err)
	}
	closeSession := sync.OnceFunc(func() {
		if err := session.Close(); err != nil {
			t.Error(err)
		}
		if cmd.ProcessState == nil || !cmd.ProcessState.Success() {
			t.Errorf("MCP adapter did not exit cleanly: %v", cmd.ProcessState)
		}
	})
	t.Cleanup(closeSession)
	return session, closeSession
}

func requireMCPTools(t *testing.T, ctx context.Context, session *mcp.ClientSession, want ...string) {
	t.Helper()
	list, err := session.ListTools(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, tool := range list.Tools {
		names = append(names, tool.Name)
	}
	slices.Sort(names)
	if !slices.Equal(names, want) {
		t.Fatalf("tools = %q, want %q", names, want)
	}
}

func callMCPTool[Out any](t *testing.T, ctx context.Context, session *mcp.ClientSession, name string, args any) Out {
	t.Helper()
	result, err := session.CallTool(ctx, &mcp.CallToolParams{Name: name, Arguments: args})
	if err != nil {
		t.Fatalf("%s: %v", name, err)
	}
	if result.IsError {
		t.Fatalf("%s: %+v", name, result.Content)
	}
	data, err := json.Marshal(result.StructuredContent)
	if err != nil {
		t.Fatal(err)
	}
	var out Out
	if err := json.Unmarshal(data, &out); err != nil {
		t.Fatalf("%s: decode %s: %v", name, data, err)
	}
	return out
}

func TestJobsMCPManagementOnly(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	dir, project, other := testRuntimeDir(t), t.TempDir(), t.TempDir()
	session, closeSession := connectJobsMCP(t, ctx, dir, other, project, false)
	requireMCPTools(t, ctx, session, "list_jobs", "read_job_logs", "stop_job")
	if result := callMCPTool[mcpListJobsResult](t, ctx, session, "list_jobs", nil); result.Jobs == nil || len(result.Jobs) != 0 {
		t.Fatalf("list without daemon = %#v", result.Jobs)
	}
	result, err := session.CallTool(ctx, &mcp.CallToolParams{
		Name: "start_job", Arguments: mcpStartJobParams{Command: "/bin/true"},
	})
	if err == nil && !result.IsError {
		t.Fatal("management-only adapter accepted start_job")
	}
	if files, err := os.ReadDir(dir); err != nil || len(files) != 0 {
		t.Fatalf("management-only adapter created daemon files: %v, %v", files, err)
	}

	id := requireJobCLI(t, dir, project, "start", "--", "/bin/sh", "-c",
		`dd if=/dev/zero bs=1024 count=257 2>/dev/null; printf '\377mcp-bytes' >&2; exec /bin/sleep 30`)
	t.Cleanup(func() { _, _ = jobCLI(dir, project, "stop", id).CombinedOutput() })
	otherID := requireJobCLI(t, dir, other, "start", "--", "/bin/sleep", "30")
	t.Cleanup(func() { _, _ = jobCLI(dir, other, "stop", otherID).CombinedOutput() })
	list := callMCPTool[mcpListJobsResult](t, ctx, session, "list_jobs", nil)
	if len(list.Jobs) != 1 || list.Jobs[0].ID != id || list.Jobs[0].State != "running" {
		t.Fatalf("pinned project list = %#v", list.Jobs)
	}
	waitUntil(t, 3*time.Second, func() bool {
		logs := callMCPTool[mcpJobLogsResult](t, ctx, session, "read_job_logs", mcpJobID{ID: id})
		if logs.Encoding != "base64" {
			return false
		}
		output, err := base64.StdEncoding.DecodeString(logs.Output)
		return err == nil && logs.Truncated && len(output) == jobLogLimit && bytes.HasSuffix(output, []byte("\xffmcp-bytes"))
	})
	for _, tool := range []string{"read_job_logs", "stop_job"} {
		result, err := session.CallTool(ctx, &mcp.CallToolParams{Name: tool, Arguments: mcpJobID{ID: otherID}})
		if err != nil || !result.IsError || len(result.Content) != 1 {
			t.Fatalf("%s across projects: %v, %v", tool, result, err)
		}
		text, ok := result.Content[0].(*mcp.TextContent)
		if !ok || !strings.Contains(text.Text, "job not found") {
			t.Fatalf("%s across projects: %v", tool, result.Content)
		}
	}
	if !callMCPTool[mcpStopJobResult](t, ctx, session, "stop_job", mcpJobID{ID: id}).Stopped {
		t.Fatal("MCP stop did not confirm termination")
	}
	list = callMCPTool[mcpListJobsResult](t, ctx, session, "list_jobs", nil)
	if len(list.Jobs) != 1 || list.Jobs[0].State != "exited" || list.Jobs[0].Signal != syscall.SIGTERM.String() {
		t.Fatalf("list after stopping = %#v", list.Jobs)
	}
	closeSession()
	requireJobCLI(t, dir, other, "stop", otherID)
	waitUntil(t, 4*time.Second, func() bool {
		_, err := os.Stat(filepath.Join(dir, "jobs.sock"))
		return errors.Is(err, os.ErrNotExist)
	})
}

func TestJobsMCPOptInStartSurvivesDisconnect(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	dir, project, other := testRuntimeDir(t), t.TempDir(), t.TempDir()
	if err := os.WriteFile(filepath.Join(project, "job.sh"), []byte(`#!/bin/sh
printf '%s:%s' "$POKE_MCP_TEST_VALUE" "$1"
exec /bin/sleep 30
`), 0o700); err != nil {
		t.Fatal(err)
	}
	session, closeSession := connectJobsMCP(t, ctx, dir, other, project, true)
	requireMCPTools(t, ctx, session, "list_jobs", "read_job_logs", "start_job", "stop_job")
	result, err := session.CallTool(ctx, &mcp.CallToolParams{
		Name: "start_job", Arguments: map[string]any{
			"command": "./job.sh", "workdir": other, "env": map[string]string{"POKE_MCP_TEST_VALUE": "override"},
		},
	})
	if err != nil || !result.IsError {
		t.Fatalf("start with per-call overrides: %v, %v", result, err)
	}
	id := callMCPTool[mcpJobID](t, ctx, session, "start_job",
		mcpStartJobParams{Command: "./job.sh", Args: []string{"$(literal)"}}).ID
	t.Cleanup(func() { _, _ = jobCLI(dir, project, "stop", id).CombinedOutput() })
	waitUntil(t, 3*time.Second, func() bool {
		logs := callMCPTool[mcpJobLogsResult](t, ctx, session, "read_job_logs", mcpJobID{ID: id})
		return logs.Output == "adapter:$(literal)" && logs.Encoding == "utf-8" && !logs.Truncated
	})
	closeSession()
	if list := requireJobCLI(t, dir, project, "list"); !strings.Contains(list, id+"  running") {
		t.Fatalf("job did not survive MCP disconnect: %q", list)
	}
	if got := requireJobCLI(t, dir, project, "logs", id); got != "adapter:$(literal)" {
		t.Fatalf("CLI logs after MCP disconnect = %q", got)
	}
	requireJobCLI(t, dir, project, "stop", id)
	waitUntil(t, 4*time.Second, func() bool {
		_, err := os.Stat(filepath.Join(dir, "jobs.sock"))
		return errors.Is(err, os.ErrNotExist)
	})
}
