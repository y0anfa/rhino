package models

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/y0anfa/rhino/internal/providers"
	"github.com/y0anfa/rhino/internal/store"
	"github.com/y0anfa/rhino/internal/template"
	"gopkg.in/yaml.v3"
)

// conditionWorkflow has a task "b" with the given condition that runs after "a"
// and beside "peer", and before "later".
func conditionWorkflow(condition string) *Workflow {
	w := manualWorkflow("cond", shellTask("a", "true"), shellTask("b", "true"), shellTask("peer", "true"), shellTask("later", "true"))
	w.Order = [][]string{{"a"}, {"b", "peer"}, {"later"}}
	w.Tasks[1].Condition = condition
	w.Inputs = map[string]Input{"env": {}}
	return w
}

func TestValidate_AcceptsConditions(t *testing.T) {
	for _, cond := range []string{
		"", "always", " never ",
		"{{task.a.status}} == success",
		"{{ task.a.status }} != skipped",
		"{{task.ghost.status}} == failed", // status conditions do not check the task
		"{{task.later.status}} != failed",
		"{{task.a.output}} == done",
		"{{task.a.output}}!=done",
		`{{ task.a.output }} == ""`,
		"{{task.a.metadata.exit_code}} == 0",
		"{{task.a.json.severity}} == high",
		"{{task.a.json.status}} == anything",
		`{{task.a.json.items.0.name}} != "two words"`,
		"{{task.a.json.x}} == 'say \"hi\" == != && || }}'",
		"{{input.env}} == prod",
	} {
		if err := conditionWorkflow(cond).Validate(); err != nil {
			t.Errorf("%q: %v", cond, err)
		}
	}
}

func TestValidate_RejectsConditions(t *testing.T) {
	const (
		form    = "invalid condition"
		left    = "the left side must be"
		literal = "the right side must be a literal, not a template"
		quotes  = "matching quotes"
		single  = "only one comparison is supported"
		order   = "which does not run in an earlier order group"
	)
	for cond, want := range map[string]string{
		"sometimes":                      form,
		"{{task.a.output}}":              form,
		"{{task.a.output}} = done":       form,
		"{{task.a.output}} > 3":          form,
		"done == {{task.a.output}}":      form,
		"x{{task.a.output}} == done":     form,
		"{{task.a.output}}x == done":     form,
		"{{task.a.output == done":        form,
		"{{task.a}} == done":             left,
		"{{task.a.outputs}} == done":     left,
		"{{task.a.output.x}} == done":    left,
		"{{task.a.metadata}} == done":    left,
		"{{task.a.metadata.}} == done":   left,
		"{{task.a.json}} == done":        left,
		"{{task.a.json.}} == done":       left,
		"{{task.a.json.x..y}} == done":   left,
		"{{task..output}} == done":       left,
		"{{input.}} == done":             left,
		"{{env.HOME}} == done":           left,
		"{{secret.key}} == done":         left,
		"{{task.a.output}} ==":           "the right side is missing",
		"{{task.a.output}} == {{x}}":     literal,
		`{{task.a.output}} == "{{x}}"`:   literal,
		`{{task.a.output}} == "done`:     quotes,
		`{{task.a.output}} == "`:         quotes,
		`{{task.a.output}} == "a" "b"`:   quotes,
		`{{task.a.output}} == "a" or b`:  quotes,
		`{{task.a.output}} == done"`:     single,
		"{{task.a.output}} === done":     single,
		"{{task.a.output}} == a == b":    single,
		"{{task.a.output}} == a!=b":      single,
		"{{task.a.output}} == a or b":    single,
		"{{task.a.status}} == maybe":     "status must be success, failed, or skipped",
		`{{task.a.status}} == "success"`: "status must be success, failed, or skipped",
		"{{task.ghost.output}} == done":  "references unknown task 'ghost'",
		"{{task.ghost.json.x}} != done":  "references unknown task 'ghost'",
		"{{input.nope}} == prod":         "references undeclared input 'nope'",
		"{{task.b.output}} == done":      order,
		"{{task.peer.json.x}} == done":   order,
		"{{task.later.metadata.x}} == 1": order,
	} {
		err := conditionWorkflow(cond).Validate()
		if err == nil || !strings.Contains(err.Error(), want) || !strings.Contains(err.Error(), "task 'b'") {
			t.Errorf("%q: expected an error for task 'b' with %q, got: %v", cond, want, err)
		}
	}
}

func TestValidate_ConditionFollowsDependsOn(t *testing.T) {
	dag := func(dependsOn ...string) *Workflow {
		w := manualWorkflow("dag", shellTask("last", "true"), shellTask("middle", "true"), shellTask("first", "true"))
		w.Order = nil
		w.Tasks[1].DependsOn = []string{"first"}
		w.Tasks[0].DependsOn = dependsOn
		w.Tasks[0].Condition = "{{task.first.output}} == x"
		return w
	}
	if err := dag("middle").Validate(); err != nil {
		t.Errorf("expected an indirect dependency to be accepted, got: %v", err)
	}
	if err := dag().Validate(); err == nil || !strings.Contains(err.Error(), "earlier order group") {
		t.Errorf("expected an error without a dependency, got: %v", err)
	}
}

func TestShouldRun_ComparesValues(t *testing.T) {
	tmplCtx := template.NewContext("wf", "d", "t", "manual")
	tmplCtx.Inputs = map[string]string{"env": "prod", "unset": "", "sly": `x" == "x`}
	tmplCtx.SetTaskResult("a", &providers.TaskResult{
		Output:   `{"severity": "high", "count": 3, "ok": false, "none": null, "tags": ["x", 1], "team": "customer support"}` + "\n",
		Metadata: map[string]string{"exit_code": "0"},
	})
	tmplCtx.SetTaskResult("plain", &providers.TaskResult{Output: "done\n"})
	// Answers that try to become part of the expression.
	for name, output := range map[string]string{
		"eq": "low == low", "ne": "high != low", "quote": `" == "`, "dquote": `"high"`,
		"tmpl": "{{input.env}}", "status": "{{task.a.status}} == success", "always": "always",
	} {
		tmplCtx.SetTaskResult(name, &providers.TaskResult{Output: output})
	}

	w := &Workflow{}
	for _, tt := range []struct {
		ref, literal string
		equal        bool
	}{
		{"task.a.json.severity", "high", true},
		{"task.a.json.severity", `"high"`, true},
		{"task.a.json.severity", "'high'", true},
		{"task.a.json.severity", "High", false},
		{"task.a.json.severity", "low", false},
		{"task.a.json.count", "3", true},
		{"task.a.json.count", "3.0", false},
		{"task.a.json.ok", "false", true},
		{"task.a.json.none", `""`, true},
		{"task.a.json.tags", `'["x",1]'`, true},
		{"task.a.json.tags.0", "x", true},
		{"task.a.json.team", `"customer support"`, true},
		{"task.a.metadata.exit_code", "0", true},
		{"task.plain.output", "done", true},
		{"input.env", "prod", true},
		{"input.env", "staging", false},
		{"input.unset", `""`, true},
		{"input.sly", "x", false},

		{"task.eq.output", "low", false},
		{"task.eq.output", `"low == low"`, true},
		{"task.ne.output", "high", false},
		{"task.ne.output", "low", false},
		{"task.quote.output", `""`, false},
		{"task.dquote.output", "high", false},
		{"task.dquote.output", `'"high"'`, true},
		{"task.tmpl.output", "prod", false},
		{"task.status.output", "success", false},
		{"task.always.output", "x", false},
	} {
		for op, want := range map[string]bool{"==": tt.equal, "!=": !tt.equal} {
			cond := "{{" + tt.ref + "}} " + op + " " + tt.literal
			if got := w.shouldRun(&Task{Name: "t", Condition: cond}, nil, tmplCtx); got != want {
				t.Errorf("%s: expected %v, got %v", cond, want, got)
			}
		}
	}
}

func TestShouldRun_KeepsStatusConditions(t *testing.T) {
	tmplCtx := template.NewContext("wf", "d", "t", "manual")
	statuses := map[string]string{"a": "failed"}
	w := &Workflow{}
	logs := captureLogs(t)
	for cond, want := range map[string]bool{
		"": true, "always": true, "never": false,
		"{{task.a.status}} == failed": true, "{{task.a.status}} != failed": false,
		"{{task.ghost.status}} == success": false, "{{task.ghost.status}} != success": true,
	} {
		if got := w.shouldRun(&Task{Condition: cond}, statuses, tmplCtx); got != want {
			t.Errorf("%q: expected %v, got %v", cond, want, got)
		}
	}
	if got := logs(); got != "" {
		t.Errorf("expected no log lines, got: %s", got)
	}
}

func TestRun_UnresolvedConditionIsFalse(t *testing.T) {
	const private = "PRIVATE-ANSWER"
	failing := shellTask("source", "echo "+private+"; exit 1")
	failing.ContinueOnError = true
	skipped := shellTask("source", "echo "+private)
	skipped.Condition = "never"

	for name, tt := range map[string]struct {
		source Task
		ref    string
	}{
		"failed":           {failing, "output"},
		"skipped":          {skipped, "output"},
		"not JSON":         {shellTask("source", "echo "+private), "json.severity"},
		"path absent":      {shellTask("source", `echo '{"other": "`+private+`"}'`), "json.severity"},
		"path in a scalar": {shellTask("source", `echo '{"severity": "`+private+`"}'`), "json.severity.x"},
		"metadata absent":  {shellTask("source", "echo "+private), "metadata.nope"},
	} {
		t.Run(name, func(t *testing.T) {
			s := useHistoryStore(t)
			logs := captureLogs(t)

			eq, ne := shellTask("eq", "true"), shellTask("ne", "true")
			eq.Condition = "{{task.source." + tt.ref + "}} == high"
			ne.Condition = "{{task.source." + tt.ref + "}} != high"
			w := manualWorkflow("unresolved", tt.source, eq, ne)
			if err := w.Validate(); err != nil {
				t.Fatal(err)
			}
			if _, err := w.Run(WithRunID(context.Background(), "run-unresolved")); err != nil {
				t.Fatal(err)
			}

			_, execs, _ := recordedRun(t, s, "run-unresolved")
			for _, task := range []string{"eq", "ne"} {
				if execs[task].Status != store.TaskStatusSkipped {
					t.Errorf("expected '%s' to be skipped, got %s", task, execs[task].Status)
				}
			}
			if got := strings.Count(logs(), "condition cannot be evaluated"); got != 2 {
				t.Errorf("expected 2 warnings, got %d:\n%s", got, logs())
			}
			if strings.Contains(logs(), private) {
				t.Errorf("the log contains the output:\n%s", logs())
			}
		})
	}
}

func TestRun_JSONInParamsAndNotifications(t *testing.T) {
	dir := t.TempDir()
	param, notice := filepath.Join(dir, "param.txt"), filepath.Join(dir, "notice.txt")

	w := manualWorkflow("json",
		shellTask("source", `echo '{"items": [{"name": "first"}]}'`),
		Task{Name: "write", Provider: "file", Params: fileParams(param, "{{task.source.json.items.0.name}}")},
	)
	w.Notifications = &NotificationConfig{OnSuccess: []NotificationChannel{
		{Provider: "file", Params: fileParams(notice, "{{task.source.json.items}}")},
	}}
	if _, err := w.Run(context.Background()); err != nil {
		t.Fatal(err)
	}
	for path, want := range map[string]string{param: "first", notice: `[{"name":"first"}]`} {
		if got, err := readFile(path); err != nil || got != want {
			t.Errorf("%s: expected %q, got %q, %v", filepath.Base(path), want, got, err)
		}
	}
}

func loadExample(t *testing.T, path string) *Workflow {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var w Workflow
	if err := yaml.Unmarshal(data, &w); err != nil {
		t.Fatalf("%s: %v", path, err)
	}
	return &w
}

func TestExamples_Validate(t *testing.T) {
	paths, err := filepath.Glob("../../workflows/*.yaml")
	if err != nil || len(paths) == 0 {
		t.Fatalf("no example workflows found: %v", err)
	}
	for _, path := range paths {
		if err := loadExample(t, path).Validate(); err != nil {
			t.Errorf("%s: %v", path, err)
		}
	}
}

func TestExample_LLMTriage(t *testing.T) {
	for name, tt := range map[string]struct {
		answer string // as it appears inside the JSON of the response
		ran    string
	}{
		"high":        {`{\"severity\": \"high\"}`, "escalate"},
		"low":         {`{\"severity\": \"low\"}`, "file-ticket"},
		"unexpected":  {`{\"severity\": \"high == high\"}`, "file-ticket"},
		"no severity": {`{}`, ""},
	} {
		t.Run(name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(rw http.ResponseWriter, _ *http.Request) {
				_, _ = io.WriteString(rw, `{"content": [{"type": "text", "text": "`+tt.answer+`"}], "stop_reason": "end_turn"}`)
			}))
			defer srv.Close()

			w := loadExample(t, "../../workflows/llm-triage.yaml")
			w.GetTask("triage").Params["base-url"] = srv.URL
			w.GetTask("triage").Params["api-key"] = "test"
			if err := w.Validate(); err != nil {
				t.Fatal(err)
			}
			results, err := w.Run(WithInputs(context.Background(), map[string]string{"report": "Checkout is down"}))
			if err != nil {
				t.Fatal(err)
			}
			for _, task := range []string{"escalate", "file-ticket"} {
				if _, ran := results[task]; ran != (task == tt.ran) {
					t.Errorf("'%s' ran: %v, expected only '%s' to run", task, ran, tt.ran)
				}
			}
		})
	}
}
