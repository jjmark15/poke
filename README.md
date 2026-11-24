# poke

Unix-only process supervisor. Run a foreground command with an HTTP restart endpoint, or let Poke manage a background job.

```bash
poke -- npm run dev
curl -X POST http://127.0.0.1:9999/poke
```

## Usage

```
poke [flags] -- <command> [args...]
```

| Flag | Default | Meaning |
|------|---------|---------|
| `-addr` | `127.0.0.1:9999` | HTTP listen address |
| `-timeout` | `5s` | Graceful kill wait before SIGKILL |

## HTTP

- `POST /poke` — kill (TERM → timeout → KILL process group) and start the command again (blocking)
- `GET /health` — liveness (`ok`)

## Managed background jobs

```bash
job_id=$(poke jobs start -- npm run dev)
poke jobs list
poke jobs logs "$job_id"
poke jobs stop "$job_id"
```

`start` runs the command with the caller's working directory and environment and prints a job ID. The daemon starts on demand and the job survives the CLI invocation. Managed jobs have no interactive input.

`list`, `logs`, and `stop` only see jobs from the current Git worktree (or the current directory outside Git). `list` shows job IDs, group state, and the original command's exit code or signal once the group is gone. `logs` writes a snapshot of the last 256 KiB of combined stdout and stderr, with a truncation notice on stderr if earlier output was discarded.

`stop` tries TERM first, then escalates after five seconds if needed. It reports when it cannot confirm termination. Programs that leave the job's process group are not covered, and a daemon crash can leave jobs running outside Poke's control.

The daemon keeps the latest 32 completed jobs across all projects, plus all active jobs, in memory. With no active jobs, it exits after ten minutes of inactivity and history is lost. Without a daemon, `list` prints nothing and `logs` and `stop` report that the job is unavailable. These commands never start the daemon. After upgrading, use the previous Poke binary to stop any jobs still managed by an incompatible daemon; Poke won't replace it.

For agent permissions, approve stopping separately from starting: `start` executes a command, while `stop` takes a Poke job ID, not a PID.

## Local MCP

Run `poke jobs mcp --workdir /absolute/path/to/project` as a local stdio MCP server. For clients that use `mcpServers` configuration:

```json
{
  "mcpServers": {
    "poke-jobs": {
      "command": "/absolute/path/to/poke",
      "args": ["jobs", "mcp", "--workdir", "/absolute/path/to/project"]
    }
  }
}
```

The default tools are `list_jobs`, `read_job_logs`, and `stop_job`. They use the same daemon and project scope as the CLI, so the server can manage jobs you start separately with `poke jobs start`. Neither connecting nor using these tools starts the daemon. `read_job_logs` reports whether the output was truncated and returns it as UTF-8 text or base64 if it isn't valid UTF-8.

Append `--allow-start` to the server arguments to expose `start_job` (`command` plus optional `args`). It executes directly, without an implicit shell, in the configured directory with the MCP server's environment, including any credentials it inherits. Calls can't override the directory or environment. Jobs survive MCP disconnect.

Keep the default configuration when the client approves an entire server at once. Enable `--allow-start` only when you want the client to execute commands and can approve launches separately from stops.

## Foreground notes

- Direct exec only (no shell). For pipes/`&&`, wrap: `poke -- sh -c 'go build -o /tmp/app && /tmp/app'`
- No file watching; something else must call `/poke`
- No auto-restart on crash; poke again to start
- Child inherits cwd/env; stdin is `/dev/null`; stdout/stderr pass through
