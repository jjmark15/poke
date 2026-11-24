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
poke jobs stop "$job_id"
```

`start` runs the command with the caller's working directory and environment and prints a job ID. The daemon starts on demand and the job survives the CLI invocation. Keep the ID: job listing and output capture are not available yet. Managed jobs have no interactive input, and their stdout and stderr are discarded.

`stop` only acts on jobs started by Poke in the current Git worktree (or the current directory outside Git). It tries TERM first, then escalates after five seconds if needed. It reports when it cannot confirm termination. Programs that leave the job's process group are not covered, and a daemon crash can leave jobs running outside Poke's control.

For agent permissions, approve stopping separately from starting: `start` executes a command, while `stop` takes a Poke job ID, not a PID.

## Foreground notes

- Direct exec only (no shell). For pipes/`&&`, wrap: `poke -- sh -c 'go build -o /tmp/app && /tmp/app'`
- No file watching; something else must call `/poke`
- No auto-restart on crash; poke again to start
- Child inherits cwd/env; stdin is `/dev/null`; stdout/stderr pass through
