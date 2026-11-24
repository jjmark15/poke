package main

import (
	"context"
	"encoding/base64"
	"errors"
	"flag"
	"io"
	"os"
	"path/filepath"
	"unicode/utf8"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

func parseJobsMCPArgs(args []string) (string, bool, error) {
	flags := flag.NewFlagSet("poke jobs mcp", flag.ContinueOnError)
	flags.SetOutput(io.Discard)
	workdir := flags.String("workdir", "", "absolute working directory")
	allowStart := flags.Bool("allow-start", false, "expose the start_job tool")
	if err := flags.Parse(args); err != nil {
		return "", false, err
	}
	if flags.NArg() != 0 || !filepath.IsAbs(*workdir) {
		return "", false, errors.New("expected --workdir with an absolute path and no positional arguments")
	}
	return *workdir, *allowStart, nil
}

type mcpJobID struct {
	ID string `json:"id" jsonschema:"Opaque job ID issued by Poke, never a PID"`
}

type mcpStartJobParams struct {
	Command string   `json:"command" jsonschema:"Executable name or path; no implicit shell"`
	Args    []string `json:"args,omitempty" jsonschema:"Arguments passed directly to the executable"`
}

type mcpJobSummary struct {
	ID       string `json:"id"`
	State    string `json:"state"`
	ExitCode *int   `json:"exit_code,omitempty"`
	Signal   string `json:"signal,omitempty"`
}

type mcpListJobsResult struct {
	Jobs []mcpJobSummary `json:"jobs"`
}

type mcpJobLogsResult struct {
	Output    string `json:"output"`
	Encoding  string `json:"encoding" jsonschema:"utf-8 or base64 (for non-UTF-8 output)"`
	Truncated bool   `json:"truncated"`
}

type mcpStopJobResult struct {
	Stopped bool `json:"stopped"`
}

func runJobsMCP(binary, runtimeDir, workdir string, allowStart bool) error {
	dir, err := filepath.EvalSymlinks(workdir)
	if err != nil {
		return err
	}
	if err := os.Chdir(dir); err != nil {
		return err
	}
	project, err := jobProject(dir)
	if err != nil {
		return err
	}
	call := func(ctx context.Context, req jobRequest) (jobReply, error) {
		if err := ctx.Err(); err != nil {
			return jobReply{}, err
		}
		req.Project = project
		return callJobDaemon(binary, runtimeDir, req)
	}

	server := mcp.NewServer(&mcp.Implementation{Name: "poke-jobs"}, nil)
	local := false
	readOnly := &mcp.ToolAnnotations{ReadOnlyHint: true, OpenWorldHint: &local}
	mcp.AddTool(server, &mcp.Tool{
		Name: "list_jobs", Description: "List managed jobs and their state in the configured project.", Annotations: readOnly,
	}, func(ctx context.Context, _ *mcp.CallToolRequest, _ struct{}) (*mcp.CallToolResult, mcpListJobsResult, error) {
		reply, err := call(ctx, jobRequest{Op: "list"})
		result := mcpListJobsResult{Jobs: make([]mcpJobSummary, 0, len(reply.Jobs))}
		for _, job := range reply.Jobs {
			summary := mcpJobSummary{ID: job.ID, State: job.State}
			if job.Exit != nil {
				summary.Signal = job.Exit.Signal
				if summary.Signal == "" {
					summary.ExitCode = &job.Exit.Code
				}
			}
			result.Jobs = append(result.Jobs, summary)
		}
		return nil, result, err
	})
	mcp.AddTool(server, &mcp.Tool{
		Name: "read_job_logs", Description: "Read a snapshot of the last 256 KiB of a managed job's combined output.", Annotations: readOnly,
	}, func(ctx context.Context, _ *mcp.CallToolRequest, args mcpJobID) (*mcp.CallToolResult, mcpJobLogsResult, error) {
		reply, err := call(ctx, jobRequest{Op: "logs", ID: args.ID})
		if err != nil {
			return nil, mcpJobLogsResult{}, err
		}
		if reply.Logs == nil {
			return nil, mcpJobLogsResult{}, errors.New("missing job logs reply")
		}
		result := mcpJobLogsResult{Truncated: reply.Logs.Truncated, Encoding: "utf-8"}
		if utf8.Valid(reply.Logs.Output) {
			result.Output = string(reply.Logs.Output)
		} else {
			result.Output = base64.StdEncoding.EncodeToString(reply.Logs.Output)
			result.Encoding = "base64"
		}
		return nil, result, nil
	})
	mcp.AddTool(server, &mcp.Tool{
		Name: "stop_job", Description: "Stop a managed job in the configured project by Poke job ID.",
		Annotations: &mcp.ToolAnnotations{IdempotentHint: true, OpenWorldHint: &local},
	}, func(ctx context.Context, _ *mcp.CallToolRequest, args mcpJobID) (*mcp.CallToolResult, mcpStopJobResult, error) {
		_, err := call(ctx, jobRequest{Op: "stop", ID: args.ID})
		return nil, mcpStopJobResult{Stopped: err == nil}, err
	})
	if allowStart {
		env := os.Environ()
		mcp.AddTool(server, &mcp.Tool{
			Name: "start_job", Description: "Execute a new background command with the server's configured working directory and environment.",
		}, func(ctx context.Context, _ *mcp.CallToolRequest, args mcpStartJobParams) (*mcp.CallToolResult, mcpJobID, error) {
			launch, err := resolveJobLaunch(dir, env, args.Command, args.Args)
			if err != nil {
				return nil, mcpJobID{}, err
			}
			reply, err := call(ctx, jobRequest{Op: "start", Launch: launch})
			return nil, mcpJobID{ID: reply.ID}, err
		})
	}
	return server.Run(context.Background(), &mcp.StdioTransport{})
}
