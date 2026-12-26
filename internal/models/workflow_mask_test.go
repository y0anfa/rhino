package models

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/y0anfa/rhino/internal/logger"
	"github.com/y0anfa/rhino/internal/providers"
	"github.com/y0anfa/rhino/internal/secrets"
	"github.com/y0anfa/rhino/internal/store"
	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
	"go.uber.org/zap/zaptest/observer"
)

func addSecret(t *testing.T, name, value string) {
	t.Helper()
	s, err := secrets.NewStore(secrets.DefaultStorePath(), "")
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Set(name, value); err != nil {
		t.Fatal(err)
	}
}

// captureLogs collects the log lines of the test and returns them as text.
func captureLogs(t *testing.T) func() string {
	t.Helper()
	core, logs := observer.New(zapcore.DebugLevel)
	previous := logger.Logger
	logger.Logger = zap.New(core)
	t.Cleanup(func() { logger.Logger = previous })
	return func() string {
		var sb strings.Builder
		for _, e := range logs.All() {
			fmt.Fprintf(&sb, "%s %v\n", e.Message, e.ContextMap())
		}
		return sb.String()
	}
}

// recordedRun returns everything the history holds on a run, as text.
func recordedRun(t *testing.T, s store.Store, runID string) (*store.WorkflowRun, map[string]*store.TaskExecution, string) {
	t.Helper()
	run, err := s.GetRun(runID)
	if err != nil {
		t.Fatal(err)
	}
	execs, err := s.GetTaskExecutions(runID)
	if err != nil {
		t.Fatal(err)
	}
	byName := make(map[string]*store.TaskExecution, len(execs))
	for _, e := range execs {
		byName[e.TaskName] = e
	}
	text, err := json.Marshal([]interface{}{run, execs})
	if err != nil {
		t.Fatal(err)
	}
	return run, byName, string(text)
}

// latestRun returns the ID of the only run of a workflow once it has finished.
func latestRun(t *testing.T, s store.Store, workflow string) string {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		runs, err := s.ListRuns(store.RunFilter{WorkflowName: workflow, Limit: 10})
		if err != nil {
			t.Fatal(err)
		}
		if len(runs) == 1 && runs[0].Status != store.RunStatusRunning {
			return runs[0].ID
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("no finished run of '%s'", workflow)
	return ""
}

func assertMasked(t *testing.T, where, text string, values ...string) {
	t.Helper()
	for _, v := range append(values, testSecretValue) {
		if strings.Contains(text, v) {
			t.Errorf("%s holds the secret %q:\n%s", where, v, text)
		}
	}
}

func TestRun_MasksSecretInFailedRequest(t *testing.T) {
	srv := httptest.NewServer(http.NotFoundHandler())
	srv.Close() // so that the request fails and Go quotes its URL

	const odd = "p@ss/w rd&é"
	for name, tt := range map[string]struct{ secret, path string }{
		"plain":           {testSecretValue, "/?key={{secret.url-key}}"},
		"raw in path":     {odd, "/{{secret.url-key}}/x"},
		"escaped by user": {odd, "/{{secret.path-key}}?key={{secret.query-key}}&raw=" + url.QueryEscape(odd) + url.PathEscape(odd)},
	} {
		t.Run(name, func(t *testing.T) {
			useSecretStore(t)
			addSecret(t, "url-key", tt.secret)
			addSecret(t, "path-key", url.PathEscape(tt.secret))
			addSecret(t, "query-key", url.QueryEscape(tt.secret))
			s := useHistoryStore(t)
			logs := captureLogs(t)
			notice := filepath.Join(t.TempDir(), "notice.txt")

			w := manualWorkflow("request", Task{Name: "call", Provider: "http", Params: map[string]interface{}{
				"method": "GET", "url": srv.URL + tt.path, "body": "{{secret.url-key}}",
			}})
			w.Notifications = &NotificationConfig{OnFailure: []NotificationChannel{
				{Provider: "file", Params: fileParams(notice, "{{workflow.error}}")},
			}}
			_, err := w.Run(WithRunID(context.Background(), "run-request"))
			if err == nil {
				t.Fatal("expected the request to fail")
			}

			run, execs, recorded := recordedRun(t, s, "run-request")
			sent, readErr := readFile(notice)
			if readErr != nil {
				t.Fatal(readErr)
			}
			forms := []string{tt.secret, url.QueryEscape(tt.secret), url.PathEscape(tt.secret), (&url.URL{Path: tt.secret}).EscapedPath()}
			for where, text := range map[string]string{
				"returned error": err.Error(), "run error": run.Error, "task error": execs["call"].Error,
				"workflow.error": sent, "log": logs(),
			} {
				if !strings.Contains(text, "***") {
					t.Errorf("%s does not show the masked URL: %s", where, text)
				}
				assertMasked(t, where, text, forms...)
			}
			assertMasked(t, "history", strings.ReplaceAll(recorded, run.WorkflowYAML, ""), testSecretValue)
		})
	}
}

func TestRun_MasksOutputAndPassesItOnIntact(t *testing.T) {
	useSecretStore(t)
	s := useHistoryStore(t)
	logs := captureLogs(t)
	out := filepath.Join(t.TempDir(), "out.txt")

	w := manualWorkflow("output",
		shellTask("print", "echo 'key={{secret.api-key}}'"),
		Task{Name: "use", Provider: "file", Params: fileParams(out, "{{task.print.output}}")},
	)
	results, err := w.Run(WithRunID(context.Background(), "run-output"))
	if err != nil {
		t.Fatal(err)
	}
	if got, err := readFile(out); err != nil || got != "key="+testSecretValue {
		t.Errorf("the next task must get the real value, got %q (%v)", got, err)
	}
	if got := results["print"].Output; got != "key="+testSecretValue+"\n" {
		t.Errorf("the returned results must stay intact, got %q", got)
	}
	_, execs, recorded := recordedRun(t, s, "run-output")
	if execs["print"].Output != "key=***\n" {
		t.Errorf("unexpected recorded output: %q", execs["print"].Output)
	}
	assertMasked(t, "history", recorded)
	assertMasked(t, "log", logs())
}

// The cut of max-output-size and of a long stderr must not leave part of a secret.
func TestRun_MasksBeforeTruncating(t *testing.T) {
	useSecretStore(t)
	s := useHistoryStore(t)

	w := manualWorkflow("cut",
		shellTask("print", "echo 'key={{secret.api-key}}'"),
		shellTask("fail", "printf '%4090s%s' x '{{secret.api-key}}' >&2; exit 1"),
	)
	w.Settings.MaxOutputSize = 10
	results, err := w.Run(WithRunID(context.Background(), "run-cut"))
	if err == nil {
		t.Fatal("expected the workflow to fail")
	}
	if got := results["print"].Output; got != "key="+testSecretValue[:6] {
		t.Errorf("unexpected truncated result: %q", got)
	}
	_, _, recorded := recordedRun(t, s, "run-cut")
	assertMasked(t, "history", recorded, testSecretValue[:4])
	assertMasked(t, "returned error", err.Error(), testSecretValue[:4])
}

// Inputs and the first task are recorded before the task that uses the secret starts.
func TestRun_MasksWhatIsRecordedBeforeTheSecretIsUsed(t *testing.T) {
	useSecretStore(t)
	s := useHistoryStore(t)

	w := manualWorkflow("early",
		shellTask("first", "echo '{{input.token}}'"),
		shellTask("second", "test '{{secret.api-key}}' = '{{input.token}}'"),
	)
	w.Inputs = map[string]Input{"token": {}, "env": {Default: "staging"}}
	ctx := WithInputs(WithRunID(context.Background(), "run-early"), map[string]string{"token": testSecretValue})
	if _, err := w.Run(ctx); err != nil {
		t.Fatal(err)
	}
	run, execs, recorded := recordedRun(t, s, "run-early")
	if run.Inputs["token"] != "***" || run.Inputs["env"] != "staging" {
		t.Errorf("unexpected recorded inputs: %v", run.Inputs)
	}
	if execs["first"].Output != "***\n" {
		t.Errorf("unexpected recorded output: %q", execs["first"].Output)
	}
	assertMasked(t, "history", recorded)
}

// A task may save a secret that a later task of the same run uses.
func TestRun_UsesAndMasksSecretChangedDuringTheRun(t *testing.T) {
	useSecretStore(t)
	s := useHistoryStore(t)
	home := filepath.Dir(filepath.Dir(secrets.DefaultStorePath()))

	fresh := t.TempDir()
	store2, err := secrets.NewStore(filepath.Join(fresh, "secrets.enc"), "")
	if err != nil {
		t.Fatal(err)
	}
	if err := store2.Set("api-key", "rotated-value"); err != nil {
		t.Fatal(err)
	}

	w := manualWorkflow("rotate",
		shellTask("rotate", fmt.Sprintf("cp '%s/secrets.enc' '%s/.rhino/secrets.enc'", fresh, home)),
		shellTask("print", "echo '{{secret.api-key}}'"),
	)
	results, err := w.Run(WithRunID(context.Background(), "run-rotate"))
	if err != nil {
		t.Fatal(err)
	}
	if got := results["print"].Output; got != "rotated-value\n" {
		t.Errorf("expected the changed secret, got %q", got)
	}
	_, _, recorded := recordedRun(t, s, "run-rotate")
	assertMasked(t, "history", recorded, "rotated-value")
}

func TestRun_ChildWorkflowMasksParentSecrets(t *testing.T) {
	for _, async := range []bool{false, true} {
		t.Run(fmt.Sprintf("async=%v", async), func(t *testing.T) {
			useSecretStore(t)
			useWorkflowsDir(t)
			s := useHistoryStore(t)
			logs := captureLogs(t)
			out := filepath.Join(t.TempDir(), "out.txt")

			// The child refers to no secret itself.
			child := manualWorkflow("child",
				Task{Name: "use", Provider: "file", Params: fileParams(out, "{{input.token}}")},
				shellTask("print", "echo '{{input.token}}'"),
				shellTask("fail", "echo '{{input.token}}' >&2; exit 1"),
			)
			child.Inputs = map[string]Input{"token": {Required: true}}
			if err := child.Save(); err != nil {
				t.Fatal(err)
			}
			parent := manualWorkflow("parent", Task{Name: "call", Provider: "workflow", Params: map[string]interface{}{
				"workflow": "child", "async": async, "inputs": map[string]interface{}{"token": "{{secret.api-key}}"},
			}})

			// Holds an async child until its parent is done.
			parentDone := make(chan struct{})
			execute := providers.WorkflowExecutor
			t.Cleanup(func() { providers.WorkflowExecutor = execute })
			providers.WorkflowExecutor = func(ctx context.Context, name string, inputs map[string]string) (map[string]*providers.TaskResult, error) {
				if async {
					<-parentDone
				}
				return execute(ctx, name, inputs)
			}
			_, err := parent.Run(WithRunID(context.Background(), "run-parent"))
			close(parentDone)
			if async != (err == nil) {
				t.Fatalf("unexpected parent error: %v", err)
			}
			if err != nil {
				assertMasked(t, "returned error", err.Error())
			}

			run, execs, recorded := recordedRun(t, s, latestRun(t, s, "child"))
			if got, err := readFile(out); err != nil || got != testSecretValue {
				t.Errorf("the child must get the real value, got %q (%v)", got, err)
			}
			if run.Inputs["token"] != "***" || execs["print"].Output != "***\n" || !strings.Contains(execs["fail"].Error, "***") {
				t.Errorf("unexpected child record: %s", recorded)
			}
			assertMasked(t, "child history", recorded)
			_, _, recorded = recordedRun(t, s, "run-parent")
			assertMasked(t, "parent history", recorded)
			assertMasked(t, "log", logs())
		})
	}
}

func TestRun_ParentMasksSecretInChildOutput(t *testing.T) {
	useSecretStore(t)
	useWorkflowsDir(t)
	s := useHistoryStore(t)

	child := manualWorkflow("child", shellTask("print", "echo '{{secret.api-key}}'"))
	if err := child.Save(); err != nil {
		t.Fatal(err)
	}
	parent := manualWorkflow("parent", Task{Name: "call", Provider: "workflow", Params: map[string]interface{}{"workflow": "child"}})
	results, err := parent.Run(WithRunID(context.Background(), "run-parent"))
	if err != nil {
		t.Fatal(err)
	}
	if got := results["call"].Output; got != "[print] "+testSecretValue+"\n\n" {
		t.Errorf("the child's output must reach the parent intact, got %q", got)
	}
	_, execs, _ := recordedRun(t, s, "run-parent")
	if got := execs["call"].Output; got != "[print] ***\n\n" {
		t.Errorf("unexpected recorded output: %q", got)
	}
}

func TestRun_NotificationMasksSecrets(t *testing.T) {
	useSecretStore(t)
	useWorkflowsDir(t)
	s := useHistoryStore(t)
	logs := captureLogs(t)

	child := manualWorkflow("notifier", shellTask("a", "true"))
	child.Inputs = map[string]Input{"token": {}}
	if err := child.Save(); err != nil {
		t.Fatal(err)
	}
	w := manualWorkflow("notify", shellTask("a", "true"))
	w.Notifications = &NotificationConfig{OnSuccess: []NotificationChannel{
		{Provider: "shell", Params: map[string]interface{}{"command": "sh", "args": []interface{}{"-c", "echo '{{secret.api-key}}' >&2; exit 1"}}},
		{Provider: "workflow", Params: map[string]interface{}{"workflow": "notifier", "inputs": map[string]interface{}{"token": "{{secret.api-key}}"}}},
	}}
	if _, err := w.Run(context.Background()); err != nil {
		t.Fatal(err)
	}
	if got := logs(); !strings.Contains(got, "notification failed") || !strings.Contains(got, "***") {
		t.Errorf("expected the masked notification error in the log, got:\n%s", got)
	}
	assertMasked(t, "log", logs())
	run, _, _ := recordedRun(t, s, latestRun(t, s, "notifier"))
	if run.Inputs["token"] != "***" {
		t.Errorf("unexpected recorded inputs: %v", run.Inputs)
	}
}

func TestRun_MaskedErrorKeepsItsCause(t *testing.T) {
	useSecretStore(t)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	// The workflow's name puts the secret in the message of a wrapped context error.
	w := manualWorkflow(testSecretValue, shellTask("a", "echo '{{secret.api-key}}'"))
	_, err := w.Run(ctx)
	if !errors.Is(err, context.Canceled) {
		t.Errorf("expected errors.Is to find context.Canceled in %v", err)
	}
	if err == nil || !strings.Contains(err.Error(), "'***'") {
		t.Errorf("expected a masked error, got %v", err)
	}

	// The same for the errors callers check for, inside a run that knows the secret.
	masker := &secrets.Masker{}
	masker.Add(testSecretValue)
	ctx = secrets.WithMasker(context.Background(), masker)
	w.Settings.MaxConcurrentRuns = 1
	release, err := acquireRunSlot(w.Name, 1)
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	for _, tt := range []struct {
		inputs map[string]string
		want   error
	}{
		{nil, ErrTooManyRuns},
		{map[string]string{"typo": "x"}, ErrInvalidInput},
	} {
		_, err := w.Run(WithInputs(ctx, tt.inputs))
		if !errors.Is(err, tt.want) {
			t.Errorf("expected errors.Is to find %v in %v", tt.want, err)
		}
		if err != nil {
			assertMasked(t, "returned error", err.Error())
		}
	}
}

func TestRun_DoesNotMaskShortSecrets(t *testing.T) {
	useSecretStore(t)
	addSecret(t, "pin", "123")
	s := useHistoryStore(t)

	w := manualWorkflow("short", shellTask("a", "echo '{{secret.pin}} 12345'"))
	if _, err := w.Run(WithRunID(context.Background(), "run-short")); err != nil {
		t.Fatal(err)
	}
	if _, execs, _ := recordedRun(t, s, "run-short"); execs["a"].Output != "123 12345\n" {
		t.Errorf("unexpected recorded output: %q", execs["a"].Output)
	}
}

func TestRun_MasksSecretsOfParallelTasks(t *testing.T) {
	useSecretStore(t)
	s := useHistoryStore(t)

	var tasks []Task
	var group, values []string
	for i := 0; i < 8; i++ {
		name, value := fmt.Sprintf("key%d", i), fmt.Sprintf("parallel-%d-value", i)
		addSecret(t, name, value)
		task := shellTask(name, fmt.Sprintf("echo '{{secret.%s}}' >&2; echo '{{secret.%s}}'; exit %d", name, name, i%2))
		tasks = append(tasks, task)
		group = append(group, name)
		values = append(values, value)
	}
	w := manualWorkflow("parallel", tasks...)
	w.Order = [][]string{group}
	_, err := w.Run(WithRunID(context.Background(), "run-parallel"))
	if err == nil {
		t.Fatal("expected the workflow to fail")
	}
	assertMasked(t, "returned error", err.Error(), values...)
	_, execs, recorded := recordedRun(t, s, "run-parallel")
	if len(execs) == 0 {
		t.Error("expected recorded tasks")
	}
	assertMasked(t, "history", recorded, values...)
}
