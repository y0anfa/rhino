# Rhino

Rhino is a mini Airflow implementation in Go. It provides a simple way to define workflows and schedule tasks.

## Features

- Define workflows in YAML format
- Schedule tasks using cron syntax
- Run tasks concurrently within a workflow
- Control the order of task execution within a workflow
- Support for triggers (multiple workflows on single port)
- Flexible configuration via YAML files and environment variables
- Built-in providers: shell, http, file, slack, discord, email, workflow, approval, and llm
- Per-task execution history with a CLI, TUI, and web dashboard
- [MCP server](docs/mcp.md), so that AI assistants can discover and run workflows

## Quick Start

1. **Configure Rhino** with a `config.yaml` file:

```yaml
workflows-dir: workflows
port: 8888
```

Or use environment variables:

```bash
export RHINO_WORKFLOWS_DIR=workflows
export RHINO_PORT=8888
```

See [CONFIG.md](CONFIG.md) for detailed configuration options.

2. **Define your workflows** in YAML files in the workflows directory. Each workflow should include:

- Settings (max-tries, timeout)
- Trigger (cron or webhook)
- Tasks (with providers and parameters)
- Order (execution sequence)

Example workflow:

```yaml
name: my-workflow
description: Example workflow
settings:
    max-tries: 3
    timeout: "30s"
trigger:
    name: cron-trigger
    type: cron
    schedule: "0 */6 * * *"  # Every 6 hours
tasks:
  - name: task1
    provider: "shell"
    params:
        command: "echo"
        args: ["Hello, World!"]
order:
  - [task1]
```

3. **Start the Rhino runner**:

```bash
./rhino runner
```

Or with custom configuration:

```bash
RHINO_PORT=9000 ./rhino runner
```

4. **Trigger workflows**:

- Cron workflows run automatically based on their schedule
- Webhook workflows can be triggered via HTTP POST:

```bash
curl -X POST http://localhost:8888/webhook/my-workflow
```

- Manual execution:

```bash
./rhino run my-workflow
```

## Workflow settings

```yaml
settings:
    max-tries: 3              # attempts per task (tasks can override with their own max-tries)
    timeout: "30s"            # per-attempt timeout (tasks can override with their own timeout)
    retry-backoff: exponential  # none | linear | exponential
    retry-base-delay: "1s"
    retry-max-delay: "1m"
    max-concurrent-runs: 1    # drop new runs while this many are already in flight (0 = unlimited)
    max-output-size: 65536    # truncate task output beyond this many bytes (0 = unlimited)
```

Every task is validated up front: names must be unique, every task must appear
exactly once in `order` (or use `depends-on`), and timeouts, backoff settings,
and conditions are checked before anything runs.

## Workflow inputs

Workflows can declare inputs and receive values when they are triggered:

```yaml
inputs:
    env:
        description: Target environment
        default: staging
    version:
        required: true
tasks:
  - name: announce
    provider: shell
    params:
        command: "echo"
        args: ["Deploying {{input.version}} to {{input.env}}"]
```

Values come from wherever the run starts, and are validated before anything
executes: a missing required input or an unknown name fails fast.

```bash
./rhino run deploy --input version=1.2.3 --input env=prod
curl -X POST localhost:8888/webhook/deploy -H 'Content-Type: application/json' -d '{"version": "1.2.3"}'
curl -X POST 'localhost:8888/webhook/deploy?version=1.2.3&env=prod'
curl -X POST localhost:9090/api/workflows/deploy/run -d '{"version": "1.2.3"}'
```

Webhook payloads may carry extra fields (they are ignored), nested JSON is
passed as a JSON string, and a non-JSON body is exposed as `{{input.body}}`
when declared. A parent workflow passes inputs to a child with the `workflow`
provider's `inputs` param. Inputs are recorded on the run and shown by
`rhino history <run-id>`.

## Conditions and templates

Tasks can be gated on the outcome of earlier tasks:

```yaml
condition: "{{task.build.status}} == success"   # also: != , and the literals always / never
```

or on what they returned, or on an input:

```yaml
condition: "{{task.triage.json.severity}} == high"
condition: '{{task.triage.json.team}} != "customer support"'
condition: "{{task.fetch.metadata.status_code}} == 200"
condition: "{{input.env}} == prod"
```

A condition is a single `==` or `!=` comparison. On the left is
`{{task.NAME.status}}`, `{{task.NAME.output}}`, `{{task.NAME.metadata.KEY}}`,
`{{task.NAME.json.PATH}}`, or `{{input.NAME}}`; on the right a literal, which needs
quotes if it is empty or contains spaces, quotes, `==`, or `!=`. Values are compared
as text, and case matters. Except for `status`, the task must run in an earlier
order group.

If there is no value, because the task failed or was skipped, its output is not
JSON, or the path or metadata key does not exist, the condition is false **for both
`==` and `!=`**, and a warning is logged. Text in a value is never read as part of
the condition, so a model's answer cannot change what is compared.

Params and notification messages can reference `{{task.NAME.output}}`,
`{{task.NAME.metadata.KEY}}`, `{{task.NAME.json.PATH}}`, `{{env.VAR}}`,
`{{secret.NAME}}`, `{{workflow.name}}`, `{{input.NAME}}`, `{{run.id}}`, and, in
failure notifications, `{{workflow.error}}`. Shell tasks expose `exit_code` as
metadata, and a failed command's stderr is included in the task error.

`{{task.NAME.json.PATH}}` reads the task output as JSON. `PATH` is a dot-separated
list of object keys and array indexes, counted from 0, such as `items.0.name`.
Strings, numbers, and booleans give their text, objects and arrays compact JSON, and
`null` an empty text. A reference that cannot be resolved is left as it is.

Do not put a model's answer in a shell command line, where it could run as code.
Choose between fixed commands with conditions instead, as
[workflows/llm-triage.yaml](workflows/llm-triage.yaml) does.

The values of the secrets a run uses are replaced by `***` in its history (task
output, errors, and inputs), its log lines, `{{workflow.error}}`, and the error it
reports, also when they are URL-escaped. Values shorter than 4 characters are not
masked, because that would garble unrelated text.

## Calling a language model

The `llm` provider sends one prompt to a model and returns the answer as the
task output:

```yaml
tasks:
  - name: summarise
    provider: llm
    timeout: "2m"             # model calls are slow; the workflow timeout is often too short
    params:
        api: anthropic        # reads ANTHROPIC_API_KEY from the environment
        model: claude-haiku-5-5
        prompt: "Summarise in three sentences:\n\n{{task.read.output}}"
```

With `api: openai` and a `base-url`, it also talks to compatible servers such as
a local Ollama, where no key is needed:

```yaml
    params:
        api: openai
        base-url: "http://localhost:11434/v1"
        model: gpt-oss:20b
        json: true
        prompt: "List the services mentioned here as a JSON array of names: {{task.read.output}}"
```

| Param | Description |
|-------|-------------|
| `api` | Required. `anthropic` (Messages API) or `openai` (Chat Completions) |
| `model` | Required. Model name, passed on as is |
| `prompt` | Required. The user message |
| `system` | System prompt |
| `max-tokens` | Limit on output tokens, including the model's thinking. Default: 8192 for `anthropic`, the server's own for `openai` (sent as `max_completion_tokens`) |
| `temperature` | Sent only when set. Current Claude and some OpenAI models reject it |
| `base-url` | Replaces `https://api.anthropic.com` (`/v1/messages` is appended) or `https://api.openai.com/v1` (`/chat/completions` is appended) |
| `api-key` | Default: `ANTHROPIC_API_KEY` or `OPENAI_API_KEY` from the environment. Required unless `base-url` is set; a key that is set is also sent to a custom `base-url` |
| `json` | When `true`, ask for JSON only, remove a surrounding code fence, and fail the task if the answer is not valid JSON, so that it is retried |

The metadata holds `model`, `input_tokens`, `output_tokens`, and `stop_reason`.
An empty answer or a refusal fails the task, and so does a JSON answer cut off by
the token limit. A text answer that was cut off is returned as is, with
`stop_reason` set to `max_tokens` (`anthropic`) or `length` (`openai`).

## Execution history

Every run and every task execution is recorded in `~/.rhino/history.db`:

```bash
./rhino history                 # recent runs
./rhino history <run-id>        # per-task status, duration, retries, and errors
./rhino history --since 24h --status failed
```

## Dashboard and API

`./rhino dashboard` serves a web UI on port 9090 (use `--port` to change it)
with a JSON API.

It listens on `127.0.0.1` only. Earlier versions listened on every network
interface; to reach the dashboard from another machine, pass the address to
listen on:

```bash
./rhino dashboard --host 0.0.0.0        # every interface
./rhino dashboard --host 192.168.1.10   # one address
```

**There is no authentication.** Anyone who can reach the dashboard can read the
run history and start workflows, including ones that run shell commands, so only
use `--host` on a network you trust.

Requests that browsers send from other sites to start a run are rejected with
`403`. On a loopback address, so are requests whose `Host` header is not
`localhost` or a loopback address, which matters if you put a proxy in front.

The API:

| Endpoint | Description |
|----------|-------------|
| `GET /api/workflows` | Workflow names |
| `GET /api/workflows/{name}` | Trigger, settings, tasks, and order of a workflow |
| `POST /api/workflows/{name}/run` | Trigger a run; returns `202` with a `run_id`. Add `?wait=true` to block until it finishes |
| `GET /api/runs?workflow=&status=&since=24h&limit=` | Recent runs |
| `GET /api/runs/{id}` | A run with its task executions |
| `GET /api/health` | Status, uptime, workflow count |

Webhook triggers on the runner (`POST /webhook/{name}`) only accept `POST` and
respond with the `run_id` of the run they started.

## Commands

- `rhino runner` - Start the workflow runner daemon
- `rhino run <workflow> [--input k=v]` - Manually run a specific workflow
- `rhino list` - List all available workflows
- `rhino describe <workflow>` - Show workflow details
- `rhino validate <workflow>` - Validate a workflow without running it
- `rhino history [run-id]` - Inspect execution history
- `rhino dashboard` - Start the web dashboard and API
- `rhino mcp` - Serve workflows to AI assistants over MCP (see [docs/mcp.md](docs/mcp.md))
- `rhino new <workflow>` - Create a new workflow
- `rhino delete <workflow>` - Delete a workflow

## Debugging

Rhino includes extensive logging to help you understand what's happening. If a workflow is not starting as expected, check the logs for error messages and warnings.
