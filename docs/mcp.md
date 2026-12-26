# MCP server

`rhino mcp` serves Rhino over the [Model Context Protocol](https://modelcontextprotocol.io), so that assistants such as Claude Code can discover your workflows, run them, and read their results. It speaks MCP on stdin and stdout and writes its logs to stderr. The assistant starts it; you do not run it by hand.

## Before you connect an assistant

**Anyone connected can run every workflow in the workflows folder, including shell tasks**, with the permissions of the user who started the server. There is no per-workflow permission. To expose only some workflows, put them in their own folder and point `RHINO_WORKFLOWS_DIR` at it. A workflow can start other workflows through the `workflow` provider.

What the assistant can read:

- Task params are never returned, because they may hold credentials. Neither is the workflow YAML stored with each run.
- Task output and errors are returned as recorded. If a task prints a secret, or an HTTP error quotes a URL that contains one, the assistant sees it.
- The run history covers all runs in `~/.rhino/history.db`, not only those the assistant started.

### Approval gates

The server has no tool that approves or rejects an approval gate: an agent must not pass its own gate. A run that reaches a gate stays `running` until a person decides with `rhino approve <approval-id>` or `rhino reject <approval-id>`, or until the gate or its task times out.

The approval ID is printed to the server's stderr, which most assistants keep in their MCP log. Pending approvals are also files named `<approval-id>.pending` in `~/.rhino/approvals`.

This only covers the MCP tools. An assistant that can also run shell commands, or a workflow that runs `rhino approve` in a shell task, can still approve a gate. Deny it that command if you rely on gates.

## Client configuration

Assistants start the server from any directory, while `config.yaml` and `workflows-dir` are relative to the current one. Set both variables to **absolute paths**:

| Variable | Value |
|----------|-------|
| `RHINO_CONFIG` | Absolute path to `config.yaml`. The file is created if it does not exist. |
| `RHINO_WORKFLOWS_DIR` | Absolute path to the workflows folder |

Use an absolute path for the `rhino` binary too, unless it is on the `PATH` of the assistant.

### Claude Code

```bash
claude mcp add rhino \
  --env RHINO_CONFIG=/home/me/rhino/config.yaml \
  --env RHINO_WORKFLOWS_DIR=/home/me/rhino/workflows \
  -- /usr/local/bin/rhino mcp
```

### Other clients

Most clients take a JSON configuration of this form:

```json
{
  "mcpServers": {
    "rhino": {
      "command": "/usr/local/bin/rhino",
      "args": ["mcp"],
      "env": {
        "RHINO_CONFIG": "/home/me/rhino/config.yaml",
        "RHINO_WORKFLOWS_DIR": "/home/me/rhino/workflows"
      }
    }
  }
}
```

## Tools

| Tool | Arguments | Returns |
|------|-----------|---------|
| `list_workflows` | | Name, description and declared inputs of each workflow. An invalid file is listed with `valid: false` and the reason. |
| `describe_workflow` | `name` | Trigger, settings, inputs, tasks and execution order |
| `run_workflow` | `name`, `inputs`, `wait_seconds` | `run_id` and `status` |
| `get_run` | `run_id` | Status and error of the run, and status, duration, error and output of its tasks |
| `list_runs` | `workflow`, `status`, `limit` | Recent runs, newest first |

A tool that fails returns an MCP tool error with the reason, for example a missing input.

### Names

A workflow's name is its file name without `.yaml`; only names returned by `list_workflows` are accepted. Runs are recorded under the `name` inside the file. If the two differ, `list_runs` accepts either.

### Running a workflow

`inputs` is an object with values for the inputs the workflow declares. Missing required inputs and undeclared ones are rejected.

`run_workflow` starts the run in the background and returns its `run_id` at once, with status `running`. With `wait_seconds`, **at most 50**, it waits for the run and returns `success` or `failed` if the run finishes in time, and `running` otherwise. The run continues either way; follow it with `get_run`.

A run rejected by `max-concurrent-runs` is not in the history. `run_workflow` reports it if it waited, and otherwise `get_run` does, for as long as the server runs.

### Reading runs

`get_run` lists tasks once they have finished or were skipped, not while they are in progress. Each output and error longer than 4000 bytes is cut, ends with a `[truncated: ...]` line, and for outputs sets `output_truncated`. The full text is available from the dashboard API at `/api/runs/<run-id>`.

`list_runs` filters by `workflow` and by `status` (`running`, `success` or `failed`), and returns 20 runs unless `limit` (1 to 100) says otherwise.

If the history database cannot be opened, `get_run` and `list_runs` say so. Workflows still run, but are not recorded.

## When the client disconnects

Active runs get 10 seconds to finish. After that they are cancelled and recorded as `failed`. If the server receives SIGINT or SIGTERM, it cancels them right away, because clients often kill the process shortly after. Start long workflows with `rhino run`, or through a trigger and `rhino runner`, if they must outlive the assistant's session.

Two cases can leave a run recorded as `running`: the server is killed with SIGKILL, or a workflow started another one with `async: true`, which the server cannot cancel.

## Troubleshooting

- **No workflows, or `no such file or directory`**: `RHINO_WORKFLOWS_DIR` is missing or relative.
- **The server exits at once with `failed to save default config`**: `RHINO_CONFIG` is missing, so Rhino tried to create `config.yaml` in the assistant's current directory.
- **Anything else**: read the server's stderr in the assistant's MCP log. `LOG_LEVEL=debug` in `env` shows more, `LOG_LEVEL=error` less.
