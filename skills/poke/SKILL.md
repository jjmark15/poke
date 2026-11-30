---
name: poke
description: Manage long-lived local processes such as dev servers and file watchers. Start a background job, check readiness, inspect logs, or stop a Poke-managed job.
---

Use `poke` from the directory the command should run in. Job IDs are scoped to the current Git worktree, or to the current directory outside Git. Run later job commands in that same scope.

1. Run `poke jobs start -- <command> [args...]` and save the job ID printed to stdout. For example, `job_id=$(poke jobs start -- npm run dev)`. Poke runs the command directly and keeps it running after the CLI exits. Keep the ID from the tool result if later shell calls won't share the variable.
2. Verify readiness with the project's normal check, such as a successful HTTP request to the dev server. The job ID and a `running` state do not establish readiness. If startup stalls or fails, use `poke jobs list` to check state and exit status, then `poke jobs logs <id>` to inspect the latest output.
3. Use `poke jobs logs <id>` to inspect output without interrupting the job. Use `poke jobs list` to recover the ID of a known job if needed.
4. When a job you started is no longer needed, use `poke jobs stop <id>` with its saved ID. To stop an existing job on request, use `poke jobs list` and confirm which ID to stop if the target is ambiguous. If the user needs the server left running, report the job ID and its URL if known.
