package models

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/y0anfa/rhino/internal/secrets"
	"github.com/y0anfa/rhino/internal/store"
)

const testSecretValue = "s3cr3t-value"

// useSecretStore points the default secret store at a temp home holding one
// secret, "api-key".
func useSecretStore(t *testing.T) {
	t.Helper()
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv(secrets.EnvSecretKey, "test-master-key")
	if path := secrets.DefaultStorePath(); !strings.HasPrefix(path, home) {
		t.Fatalf("secret store is outside the temp home: %s", path)
	}
	s, err := secrets.NewStore(secrets.DefaultStorePath(), "")
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Set("api-key", testSecretValue); err != nil {
		t.Fatal(err)
	}
}

func fileParams(path, content string) map[string]interface{} {
	return map[string]interface{}{"operation": "write", "path": path, "content": content}
}

func TestRun_ResolvesSecretAndKeepsTemplateInHistory(t *testing.T) {
	useSecretStore(t)
	s := useHistoryStore(t)
	out := filepath.Join(t.TempDir(), "out.txt")

	w := manualWorkflow("secret", Task{Name: "a", Provider: "file", Params: fileParams(out, "key={{secret.api-key}}")})
	if _, err := w.Run(WithRunID(context.Background(), "run-secret")); err != nil {
		t.Fatal(err)
	}
	if got, err := readFile(out); err != nil || got != "key="+testSecretValue {
		t.Errorf("secret was not resolved: %q (%v)", got, err)
	}

	run, err := s.GetRun("run-secret")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(run.WorkflowYAML, "{{secret.api-key}}") || strings.Contains(run.WorkflowYAML, testSecretValue) {
		t.Errorf("history must keep the unresolved template, got:\n%s", run.WorkflowYAML)
	}
}

func TestRun_ResolvesSecretInHTTPHeaders(t *testing.T) {
	useSecretStore(t)
	var got string
	srv := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		got = r.Header.Get("Authorization")
	}))
	defer srv.Close()

	w := manualWorkflow("headers", Task{Name: "call", Provider: "http", Params: map[string]interface{}{
		"method":  "GET",
		"url":     srv.URL,
		"headers": map[string]interface{}{"Authorization": "Bearer {{secret.api-key}}"},
	}})
	if _, err := w.Run(context.Background()); err != nil {
		t.Fatal(err)
	}
	if got != "Bearer "+testSecretValue {
		t.Errorf("unexpected Authorization header: %q", got)
	}
}

func TestRun_UnresolvableSecretFailsTask(t *testing.T) {
	tests := []struct {
		name   string
		key    string
		secret string
		want   []string
	}{
		{"missing secret", "test-master-key", "nope", []string{"'nope'", "rhino secret set nope"}},
		{"missing key", "", "api-key", []string{"'api-key'", secrets.EnvSecretKey}},
		{"wrong key", "other-key", "api-key", []string{"'api-key'", secrets.EnvSecretKey}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			useSecretStore(t)
			t.Setenv(secrets.EnvSecretKey, tt.key)
			s := useHistoryStore(t)
			out := filepath.Join(t.TempDir(), "out.txt")

			w := manualWorkflow("unresolvable",
				Task{Name: "a", Provider: "file", Params: fileParams(out, "{{secret."+tt.secret+"}}")},
				shellTask("after", "echo reached"),
			)
			w.Settings.MaxTries = 3

			results, err := w.Run(WithRunID(context.Background(), "run-stop"))
			if err == nil {
				t.Fatal("expected the workflow to fail")
			}
			for _, want := range tt.want {
				if !strings.Contains(err.Error(), want) {
					t.Errorf("expected error to contain %q, got: %v", want, err)
				}
			}
			if strings.Contains(err.Error(), testSecretValue) {
				t.Errorf("error leaks the secret value: %v", err)
			}
			if _, ok := results["after"]; ok {
				t.Error("expected the workflow to stop at the failed task")
			}
			if _, statErr := os.Stat(out); !os.IsNotExist(statErr) {
				t.Errorf("provider was called despite the unresolved secret (stat: %v)", statErr)
			}
			execs, err := s.GetTaskExecutions("run-stop")
			if err != nil {
				t.Fatal(err)
			}
			if len(execs) != 1 || execs[0].Status != store.TaskStatusFailed || execs[0].Retries != 0 || !strings.Contains(execs[0].Error, tt.want[0]) {
				t.Errorf("expected one failed execution without retries, got %+v", execs)
			}

			w.Tasks[0].ContinueOnError = true
			results, err = w.Run(context.Background())
			if err != nil {
				t.Fatalf("continue-on-error was not respected: %v", err)
			}
			if _, ok := results["after"]; !ok {
				t.Error("expected the next task to run with continue-on-error")
			}
		})
	}
}

func TestRun_WithoutSecretsDoesNotOpenStore(t *testing.T) {
	useSecretStore(t)
	t.Setenv(secrets.EnvSecretKey, "")
	if err := os.WriteFile(secrets.DefaultStorePath(), []byte("corrupt"), 0600); err != nil {
		t.Fatal(err)
	}

	w := manualWorkflow("no-secrets", shellTask("a", "echo {{workflow.name}}"))
	if _, err := w.Run(context.Background()); err != nil {
		t.Fatalf("a workflow without secrets must not need the store: %v", err)
	}
}

func TestRun_NotificationSecrets(t *testing.T) {
	useSecretStore(t)
	dir := t.TempDir()
	bad, good := filepath.Join(dir, "bad.txt"), filepath.Join(dir, "good.txt")

	w := manualWorkflow("notify-secret", shellTask("a", "true"))
	w.Notifications = &NotificationConfig{OnSuccess: []NotificationChannel{
		{Provider: "file", Params: fileParams(bad, "{{secret.nope}}")},
		{Provider: "file", Params: fileParams(good, "{{secret.api-key}}")},
	}}
	if _, err := w.Run(context.Background()); err != nil {
		t.Fatalf("an unresolvable notification must not fail the run: %v", err)
	}
	if _, err := os.Stat(bad); !os.IsNotExist(err) {
		t.Errorf("notification with an unresolvable secret was sent (stat: %v)", err)
	}
	if got, err := readFile(good); err != nil || got != testSecretValue {
		t.Errorf("notification secret was not resolved: %q (%v)", got, err)
	}
}

func TestRun_DoesNotExpandSecretsFromOutputOrInput(t *testing.T) {
	useSecretStore(t)
	out := filepath.Join(t.TempDir(), "out.txt")
	const literal = "{{secret.api-key}}"

	// The braces are split so that the script itself holds no template.
	w := manualWorkflow("single-pass",
		shellTask("a", "printf '{%s}' '{secret.api-key}'"),
		Task{Name: "b", Provider: "file", Params: fileParams(out, "{{task.a.output}} {{input.text}}")},
	)
	w.Inputs = map[string]Input{"text": {}}
	if _, err := w.Run(WithInputs(context.Background(), map[string]string{"text": literal})); err != nil {
		t.Fatal(err)
	}
	if got, err := readFile(out); err != nil || got != literal+" "+literal {
		t.Errorf("expected the text to stay unexpanded, got %q (%v)", got, err)
	}
}

func TestRun_ChildWorkflowResolvesSecret(t *testing.T) {
	useSecretStore(t)
	useWorkflowsDir(t)
	out := filepath.Join(t.TempDir(), "out.txt")

	child := manualWorkflow("child", Task{Name: "a", Provider: "file", Params: fileParams(out, "{{secret.api-key}}")})
	if err := child.Save(); err != nil {
		t.Fatal(err)
	}
	parent := manualWorkflow("parent", Task{Name: "call", Provider: "workflow", Params: map[string]interface{}{"workflow": "child"}})
	if _, err := parent.Run(context.Background()); err != nil {
		t.Fatal(err)
	}
	if got, err := readFile(out); err != nil || got != testSecretValue {
		t.Errorf("child workflow did not resolve the secret: %q (%v)", got, err)
	}
}
