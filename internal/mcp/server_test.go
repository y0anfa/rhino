package mcp

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	sdk "github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/y0anfa/rhino/internal/config"
	"github.com/y0anfa/rhino/internal/store"
)

const greetWorkflow = `name: greet
description: says hello
settings:
  max-tries: 1
  timeout: 5s
trigger:
  name: t1
  type: manual
inputs:
  count:
    description: how many
    required: true
  env:
    default: staging
tasks:
  - name: hello
    description: prints the inputs
    provider: shell
    params:
      command: echo
      args: ["s3cr3t-param", "{{input.env}}/{{input.count}}"]
order:
  - [hello]
`

// shellWorkflow returns a workflow with a single task that runs a shell script.
func shellWorkflow(name, script, extraSettings string) string {
	return `name: ` + name + `
settings:
  max-tries: 1
  timeout: 30s
` + extraSettings + `trigger:
  name: t1
  type: manual
tasks:
  - name: work
    provider: shell
    params:
      command: sh
      args: ["-c", "` + script + `"]
order:
  - [work]
`
}

// setup points Rhino at a temporary workflows folder and history database, and
// returns the workflows folder.
func setup(t *testing.T, workflows map[string]string) string {
	t.Helper()
	dir := t.TempDir()
	wfDir := filepath.Join(dir, "workflows")
	if err := os.MkdirAll(wfDir, 0755); err != nil {
		t.Fatal(err)
	}
	for file, content := range workflows {
		if err := os.WriteFile(filepath.Join(wfDir, file), []byte(content), 0644); err != nil {
			t.Fatal(err)
		}
	}
	cfgPath := filepath.Join(dir, "config.yaml")
	if err := os.WriteFile(cfgPath, []byte("workflows-dir: "+wfDir+"\nport: 8888\n"), 0644); err != nil {
		t.Fatal(err)
	}
	t.Setenv(config.EnvConfigPath, cfgPath)
	t.Setenv(config.EnvWorkflowsDir, "")
	config.Reset()
	t.Cleanup(config.Reset)

	if err := store.Init(filepath.Join(dir, "history.db")); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(store.CloseGlobal)
	return wfDir
}

type testClient struct {
	*sdk.ClientSession
	server *Server
	// stop cancels the context given to Serve; served is closed when it returns.
	stop   context.CancelFunc
	served chan struct{}
}

// connect serves a client over the SDK's in-memory transport.
func connect(t *testing.T, grace time.Duration) *testClient {
	t.Helper()
	clientSide, serverSide := sdk.NewInMemoryTransports()
	ctx, stop := context.WithCancel(context.Background())
	c := &testClient{server: NewServer("test"), stop: stop, served: make(chan struct{})}
	c.server.grace = grace
	go func() {
		defer close(c.served)
		if err := c.server.Serve(ctx, serverSide); err != nil {
			t.Errorf("Serve failed: %v", err)
		}
	}()

	session, err := sdk.NewClient(&sdk.Implementation{Name: "test"}, nil).Connect(context.Background(), clientSide, nil)
	if err != nil {
		t.Fatal(err)
	}
	c.ClientSession = session
	t.Cleanup(func() {
		stop()
		session.Close()
		c.waitServed(t)
	})
	return c
}

func (c *testClient) waitServed(t *testing.T) {
	t.Helper()
	select {
	case <-c.served:
	case <-time.After(10 * time.Second):
		t.Fatal("Serve did not return")
	}
}

func (c *testClient) call(t *testing.T, tool string, args map[string]any) (text string, isError bool) {
	t.Helper()
	res, err := c.CallTool(context.Background(), &sdk.CallToolParams{Name: tool, Arguments: args})
	if err != nil {
		t.Fatalf("%s: protocol error: %v", tool, err)
	}
	if len(res.Content) != 1 {
		t.Fatalf("%s: expected one content block, got %d", tool, len(res.Content))
	}
	return res.Content[0].(*sdk.TextContent).Text, res.IsError
}

// ok calls a tool that must succeed and decodes its result into out.
func (c *testClient) ok(t *testing.T, tool string, args map[string]any, out any) string {
	t.Helper()
	text, isError := c.call(t, tool, args)
	if isError {
		t.Fatalf("%s failed: %s", tool, text)
	}
	if err := json.Unmarshal([]byte(text), out); err != nil {
		t.Fatalf("%s returned invalid JSON: %v\n%s", tool, err, text)
	}
	return text
}

// fails calls a tool that must return a tool error mentioning want.
func (c *testClient) fails(t *testing.T, tool string, args map[string]any, want string) {
	t.Helper()
	text, isError := c.call(t, tool, args)
	if !isError || !strings.Contains(text, want) {
		t.Errorf("%s(%v): expected a tool error containing %q, got isError=%v: %s", tool, args, want, isError, text)
	}
}

func (c *testClient) waitForStatus(t *testing.T, runID string, want store.RunStatus) getRunOutput {
	t.Helper()
	var out getRunOutput
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		out = getRunOutput{}
		c.ok(t, "get_run", map[string]any{"run_id": runID}, &out)
		if out.Status == want {
			return out
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("run %s: expected status %s, got %+v", runID, want, out)
	return out
}

func TestTools_NoneDecidesApprovals(t *testing.T) {
	setup(t, nil)
	c := connect(t, 0)
	res, err := c.ListTools(context.Background(), nil)
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, tool := range res.Tools {
		names = append(names, tool.Name)
	}
	if got := strings.Join(names, " "); got != "describe_workflow get_run list_runs list_workflows run_workflow" {
		t.Errorf("unexpected tools: %s", got)
	}
}

func TestListWorkflows_ReportsInvalidOnes(t *testing.T) {
	setup(t, map[string]string{
		"broken.yaml":  "name: [unclosed",
		"empty.yaml":   "name: empty\ndescription: has no tasks\n",
		"greet.yaml":   greetWorkflow,
		"other.yml":    greetWorkflow,
		"webhook.yaml": strings.Replace(greetWorkflow, "provider: shell\n    params:\n      command: echo\n      args:", "provider: slack\n    params:\n      webhook-url: hooks.example.com/T0/s3cr3t\n      message:", 1),
	})
	c := connect(t, 0)

	var out listWorkflowsOutput
	text := c.ok(t, "list_workflows", nil, &out)
	got := map[string]workflowEntry{}
	for _, w := range out.Workflows {
		got[w.Name] = w
	}
	if len(got) != 5 {
		t.Fatalf("expected all 5 files to be listed, got %s", text)
	}
	if w := got["greet"]; !w.Valid || w.Description != "says hello" || !w.Inputs["count"].Required || w.Inputs["env"].Default != "staging" {
		t.Errorf("unexpected entry for the valid workflow: %+v", w)
	}
	for _, name := range []string{"broken", "empty", "other", "webhook"} {
		if w := got[name]; w.Valid || w.Error == "" {
			t.Errorf("expected '%s' to be reported as invalid, got %+v", name, w)
		}
	}
	if strings.Contains(text, "s3cr3t") {
		t.Errorf("a webhook URL leaked through a validation error: %s", text)
	}
}

func TestDescribeWorkflow_LeavesOutParams(t *testing.T) {
	setup(t, map[string]string{"greet.yaml": greetWorkflow})
	c := connect(t, 0)

	var out describeWorkflowOutput
	text := c.ok(t, "describe_workflow", map[string]any{"name": "greet"}, &out)
	if out.Trigger.Type != "manual" || out.Settings.Timeout != "5s" || len(out.Inputs) != 2 ||
		len(out.Tasks) != 1 || out.Tasks[0].Provider != "shell" || len(out.Order) != 1 {
		t.Errorf("incomplete description: %s", text)
	}
	if strings.Contains(text, "s3cr3t-param") || strings.Contains(text, "params") {
		t.Errorf("task params leaked: %s", text)
	}
}

func TestRunWorkflow_SuccessAndGetRun(t *testing.T) {
	setup(t, map[string]string{"greet.yaml": greetWorkflow})
	c := connect(t, 0)

	var run runWorkflowOutput
	c.ok(t, "run_workflow", map[string]any{
		"name": "greet", "inputs": map[string]any{"count": 1000000, "env": "prod"}, "wait_seconds": 10,
	}, &run)
	if run.Status != store.RunStatusSuccess || run.RunID == "" {
		t.Fatalf("expected a successful run, got %+v", run)
	}

	var got getRunOutput
	text := c.ok(t, "get_run", map[string]any{"run_id": run.RunID}, &got)
	if got.Status != store.RunStatusSuccess || got.CompletedAt == nil || len(got.Tasks) != 1 {
		t.Fatalf("unexpected run: %s", text)
	}
	if task := got.Tasks[0]; task.Status != store.TaskStatusSuccess || !strings.Contains(task.Output, "prod/1000000") {
		t.Errorf("task did not see the inputs as given: %+v", task)
	}
	if strings.Contains(text, "max-tries") {
		t.Errorf("the stored workflow YAML leaked: %s", text)
	}
}

func TestRunWorkflow_ReportsFailure(t *testing.T) {
	setup(t, map[string]string{"fail.yaml": shellWorkflow("fail", "echo boom >&2; exit 3", "")})
	c := connect(t, 0)

	var run runWorkflowOutput
	c.ok(t, "run_workflow", map[string]any{"name": "fail", "wait_seconds": 10}, &run)
	if run.Status != store.RunStatusFailed || !strings.Contains(run.Error, "boom") {
		t.Fatalf("expected a failed run with its error, got %+v", run)
	}
	var got getRunOutput
	c.ok(t, "get_run", map[string]any{"run_id": run.RunID}, &got)
	if len(got.Tasks) != 1 || !strings.Contains(got.Tasks[0].Error, "boom") {
		t.Errorf("expected the task error, got %+v", got)
	}
}

func TestRunWorkflow_RejectsBadArguments(t *testing.T) {
	wfDir := setup(t, map[string]string{"greet.yaml": greetWorkflow, "empty.yaml": "name: empty\n"})
	// A valid workflow outside the folder, which LoadWorkflow would happily read.
	if err := os.WriteFile(filepath.Join(wfDir, "..", "outside.yaml"), []byte(shellWorkflow("outside", "true", "")), 0644); err != nil {
		t.Fatal(err)
	}
	c := connect(t, 0)

	good := map[string]any{"count": 1}
	c.fails(t, "run_workflow", map[string]any{"name": "greet"}, "requires input(s) count")
	c.fails(t, "run_workflow", map[string]any{"name": "greet", "inputs": map[string]any{"count": 1, "typo": "x"}}, "does not declare input(s) typo")
	c.fails(t, "run_workflow", map[string]any{"name": "greet", "inputs": "count=1"}, "inputs")
	c.fails(t, "run_workflow", map[string]any{"name": "greet", "inputs": good, "wait_seconds": maxWaitSeconds + 1}, "between 0 and 50")
	c.fails(t, "run_workflow", map[string]any{"name": "greet", "inputs": good, "wait_seconds": -1}, "between 0 and 50")
	c.fails(t, "run_workflow", map[string]any{"name": "empty"}, "is invalid")
	for _, name := range []string{"nope", "", "../outside", "../workflows/greet", "./greet", filepath.Join(wfDir, "greet")} {
		c.fails(t, "run_workflow", map[string]any{"name": name}, "not found")
		c.fails(t, "describe_workflow", map[string]any{"name": name}, "not found")
	}

	var runs listRunsOutput
	c.ok(t, "list_runs", nil, &runs)
	if len(runs.Runs) != 0 {
		t.Errorf("expected no run to be started, got %+v", runs.Runs)
	}
}

func TestRunWorkflow_WaitTimesOutAndRunContinues(t *testing.T) {
	setup(t, map[string]string{"slow.yaml": shellWorkflow("slow", "sleep 2; echo finished", "")})
	c := connect(t, 0)

	var run runWorkflowOutput
	c.ok(t, "run_workflow", map[string]any{"name": "slow", "wait_seconds": 1}, &run)
	if run.Status != store.RunStatusRunning || run.RunID == "" {
		t.Fatalf("expected a running run, got %+v", run)
	}
	got := c.waitForStatus(t, run.RunID, store.RunStatusSuccess)
	if len(got.Tasks) != 1 || !strings.Contains(got.Tasks[0].Output, "finished") {
		t.Errorf("the run did not continue after the call returned: %+v", got)
	}
}

func TestRunWorkflow_ReturnsAtOnceWithUsableID(t *testing.T) {
	setup(t, map[string]string{"slow.yaml": shellWorkflow("slow", "sleep 1", "")})
	c := connect(t, 0)

	var run runWorkflowOutput
	c.ok(t, "run_workflow", map[string]any{"name": "slow"}, &run)
	var got getRunOutput
	c.ok(t, "get_run", map[string]any{"run_id": run.RunID}, &got)
	if run.Status != store.RunStatusRunning || got.Status != store.RunStatusRunning {
		t.Errorf("expected the run to be running, got %+v and %+v", run, got)
	}
	c.waitForStatus(t, run.RunID, store.RunStatusSuccess)
}

func TestRunWorkflow_TooManyRuns(t *testing.T) {
	setup(t, map[string]string{"single.yaml": shellWorkflow("single", "sleep 1", "  max-concurrent-runs: 1\n")})
	c := connect(t, 0)

	var first, second runWorkflowOutput
	c.ok(t, "run_workflow", map[string]any{"name": "single"}, &first)
	// Wait until the first run holds the slot, which it does once it is recorded.
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if _, err := store.Global().GetRun(first.RunID); err == nil {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	c.fails(t, "run_workflow", map[string]any{"name": "single", "wait_seconds": 5}, "max concurrent runs reached")

	// Without waiting, the rejection either shows at once or through get_run.
	text, isError := c.call(t, "run_workflow", map[string]any{"name": "single"})
	if isError {
		if !strings.Contains(text, "max concurrent runs reached") {
			t.Errorf("unexpected error: %s", text)
		}
		return
	}
	if err := json.Unmarshal([]byte(text), &second); err != nil {
		t.Fatal(err)
	}
	got := c.waitForStatus(t, second.RunID, store.RunStatusFailed)
	if !strings.Contains(got.Error, "max concurrent runs reached") {
		t.Errorf("expected the rejection to be explained, got %+v", got)
	}
}

func TestGetRun_TruncatesLongOutput(t *testing.T) {
	setup(t, map[string]string{"chatty.yaml": shellWorkflow("chatty", "printf 'x%.0s' $(seq 1 9000)", "")})
	c := connect(t, 0)

	var run runWorkflowOutput
	c.ok(t, "run_workflow", map[string]any{"name": "chatty", "wait_seconds": 10}, &run)
	var got getRunOutput
	c.ok(t, "get_run", map[string]any{"run_id": run.RunID}, &got)
	if len(got.Tasks) != 1 {
		t.Fatalf("expected one task, got %+v", got)
	}
	task := got.Tasks[0]
	if !task.OutputTruncated || len(task.Output) > maxTextBytes+100 || !strings.Contains(task.Output, "first 4000 of 9000 bytes") {
		t.Errorf("expected marked truncation, got truncated=%v and %d bytes", task.OutputTruncated, len(task.Output))
	}
}

func TestTruncate_KeepsCharactersWhole(t *testing.T) {
	got, truncated := truncate("a" + strings.Repeat("é", maxTextBytes))
	if !truncated || !strings.HasPrefix(got, "aé") || !strings.Contains(got, "é\n[truncated: showing the first 3999 of 8001 bytes]") {
		t.Errorf("unexpected truncation: ...%q", got[len(got)-80:])
	}
}

func TestGetRun_UnknownID(t *testing.T) {
	setup(t, nil)
	c := connect(t, 0)
	c.fails(t, "get_run", map[string]any{"run_id": "nope"}, "run 'nope' not found")
}

func TestListRuns_Filters(t *testing.T) {
	setup(t, map[string]string{
		// Its runs are recorded under the name inside the file.
		"ok-file.yaml": shellWorkflow("ok", "true", ""),
		"fail.yaml":    shellWorkflow("fail", "false", ""),
	})
	c := connect(t, 0)
	for _, name := range []string{"ok-file", "fail", "ok-file"} {
		var run runWorkflowOutput
		c.ok(t, "run_workflow", map[string]any{"name": name, "wait_seconds": 10}, &run)
	}

	for _, tc := range []struct {
		args map[string]any
		want int
	}{
		{nil, 3},
		{map[string]any{"workflow": "ok-file"}, 2},
		{map[string]any{"workflow": "ok"}, 2},
		{map[string]any{"status": "failed"}, 1},
		{map[string]any{"workflow": "ok-file", "status": "failed"}, 0},
		{map[string]any{"limit": 1}, 1},
	} {
		var out listRunsOutput
		text := c.ok(t, "list_runs", tc.args, &out)
		if len(out.Runs) != tc.want {
			t.Errorf("list_runs(%v): expected %d runs, got %s", tc.args, tc.want, text)
		}
	}
	c.fails(t, "list_runs", map[string]any{"status": "done"}, "invalid status 'done'")
	c.fails(t, "list_runs", map[string]any{"limit": maxRunLimit + 1}, "limit must be between")
}

func TestStoreUnavailable(t *testing.T) {
	setup(t, map[string]string{"ok.yaml": shellWorkflow("ok", "true", "")})
	store.CloseGlobal()
	c := connect(t, 0)

	c.fails(t, "get_run", map[string]any{"run_id": "x"}, "history store is unavailable")
	c.fails(t, "list_runs", nil, "history store is unavailable")
	var run runWorkflowOutput
	c.ok(t, "run_workflow", map[string]any{"name": "ok", "wait_seconds": 10}, &run)
	if run.Status != store.RunStatusSuccess || !strings.Contains(run.Note, "unavailable") {
		t.Errorf("expected the run to work and the note to warn, got %+v", run)
	}
}

func TestBrokenConfig(t *testing.T) {
	setup(t, nil)
	t.Setenv(config.EnvPort, "not-a-port")
	c := connect(t, 0)
	c.fails(t, "list_workflows", nil, "RHINO_PORT")
}

func TestDisconnect_LetsRunsFinish(t *testing.T) {
	setup(t, map[string]string{"slow.yaml": shellWorkflow("slow", "sleep 1", "")})
	c := connect(t, 10*time.Second)
	var run runWorkflowOutput
	c.ok(t, "run_workflow", map[string]any{"name": "slow"}, &run)
	c.Close()
	c.waitServed(t)
	assertRecorded(t, run.RunID, store.RunStatusSuccess)
}

func TestDisconnect_CancelsRunsAfterGrace(t *testing.T) {
	setup(t, map[string]string{"stuck.yaml": shellWorkflow("stuck", "sleep 30", "")})
	c := connect(t, 300*time.Millisecond)
	// Several at once, because they all write their final status together.
	ids := make([]string, 8)
	for i := range ids {
		var run runWorkflowOutput
		c.ok(t, "run_workflow", map[string]any{"name": "stuck"}, &run)
		ids[i] = run.RunID
	}
	c.Close()
	c.waitServed(t)
	for _, id := range ids {
		assertRecorded(t, id, store.RunStatusFailed)
	}
}

func TestStop_CancelsRunsWithoutGrace(t *testing.T) {
	setup(t, map[string]string{"stuck.yaml": shellWorkflow("stuck", "sleep 30", "")})
	c := connect(t, time.Minute)
	var run runWorkflowOutput
	c.ok(t, "run_workflow", map[string]any{"name": "stuck"}, &run)

	// A call that is still waiting must not hold up the shutdown.
	waiting := make(chan struct{})
	go func() {
		defer close(waiting)
		_, _ = c.CallTool(context.Background(), &sdk.CallToolParams{
			Name: "run_workflow", Arguments: map[string]any{"name": "stuck", "wait_seconds": maxWaitSeconds},
		})
	}()
	time.Sleep(300 * time.Millisecond)
	c.stop()
	c.waitServed(t)
	<-waiting

	runs, err := store.Global().ListRuns(store.RunFilter{})
	if err != nil || len(runs) != 2 {
		t.Fatalf("expected two recorded runs, got %d: %v", len(runs), err)
	}
	for _, r := range runs {
		assertRecorded(t, r.ID, store.RunStatusFailed)
	}
}

func assertRecorded(t *testing.T, runID string, want store.RunStatus) {
	t.Helper()
	run, err := store.Global().GetRun(runID)
	if err != nil {
		t.Fatal(err)
	}
	if run.Status != want {
		t.Errorf("run %s: expected status %s, got %s (%s)", runID, want, run.Status, run.Error)
	}
}
