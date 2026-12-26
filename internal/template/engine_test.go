package template

import (
	"strings"
	"testing"

	"github.com/y0anfa/rhino/internal/providers"
)

func TestResolve_EnvVar(t *testing.T) {
	t.Setenv("TEST_VAR", "hello")
	ctx := NewContext("wf", "desc", "t1", "manual")
	got := ctx.Resolve("value is {{env.TEST_VAR}}")
	if got != "value is hello" {
		t.Errorf("expected 'value is hello', got '%s'", got)
	}
}

func TestResolve_TaskOutput(t *testing.T) {
	ctx := NewContext("wf", "desc", "t1", "manual")
	ctx.SetTaskResult("task1", &providers.TaskResult{Output: "result123"})
	got := ctx.Resolve("output: {{task.task1.output}}")
	if got != "output: result123" {
		t.Errorf("expected 'output: result123', got '%s'", got)
	}
}

func TestResolve_TaskMetadata(t *testing.T) {
	ctx := NewContext("wf", "desc", "t1", "manual")
	ctx.SetTaskResult("task1", &providers.TaskResult{
		Metadata: map[string]string{"status_code": "200"},
	})
	got := ctx.Resolve("status: {{task.task1.metadata.status_code}}")
	if got != "status: 200" {
		t.Errorf("expected 'status: 200', got '%s'", got)
	}
}

func TestResolve_WorkflowMetadata(t *testing.T) {
	ctx := NewContext("my-wf", "my desc", "t1", "cron")
	got := ctx.Resolve("{{workflow.name}} - {{workflow.description}}")
	if got != "my-wf - my desc" {
		t.Errorf("expected 'my-wf - my desc', got '%s'", got)
	}
}

func TestResolve_TriggerMetadata(t *testing.T) {
	ctx := NewContext("wf", "desc", "my-trigger", "webhook")
	got := ctx.Resolve("{{trigger.name}}/{{trigger.type}}")
	if got != "my-trigger/webhook" {
		t.Errorf("expected 'my-trigger/webhook', got '%s'", got)
	}
}

func TestResolve_Timestamp(t *testing.T) {
	ctx := NewContext("wf", "desc", "t1", "manual")
	got := ctx.Resolve("at {{timestamp}}")
	if !strings.HasPrefix(got, "at 20") {
		t.Errorf("expected timestamp, got '%s'", got)
	}
}

func TestResolve_Date(t *testing.T) {
	ctx := NewContext("wf", "desc", "t1", "manual")
	got := ctx.Resolve("on {{date}}")
	if !strings.HasPrefix(got, "on 20") {
		t.Errorf("expected date, got '%s'", got)
	}
}

func TestResolve_UnknownExpression(t *testing.T) {
	ctx := NewContext("wf", "desc", "t1", "manual")
	got := ctx.Resolve("{{unknown.expr}}")
	if got != "{{unknown.expr}}" {
		t.Errorf("expected unchanged placeholder, got '%s'", got)
	}
}

func TestResolve_MissingTask(t *testing.T) {
	ctx := NewContext("wf", "desc", "t1", "manual")
	got := ctx.Resolve("{{task.missing.output}}")
	if got != "{{task.missing.output}}" {
		t.Errorf("expected unchanged placeholder, got '%s'", got)
	}
}

func TestResolveParams(t *testing.T) {
	ctx := NewContext("wf", "desc", "t1", "manual")
	ctx.SetTaskResult("t1", &providers.TaskResult{Output: "val"})

	params := map[string]interface{}{
		"key":  "{{task.t1.output}}",
		"list": []interface{}{"{{workflow.name}}", "literal"},
		"num":  42,
	}
	resolved, err := ResolveParams(params, ctx)
	if err != nil {
		t.Fatal(err)
	}

	if resolved["key"] != "val" {
		t.Errorf("expected 'val', got '%v'", resolved["key"])
	}
	list := resolved["list"].([]interface{})
	if list[0] != "wf" {
		t.Errorf("expected 'wf', got '%v'", list[0])
	}
	if list[1] != "literal" {
		t.Errorf("expected 'literal', got '%v'", list[1])
	}
	if resolved["num"] != 42 {
		t.Errorf("expected 42, got '%v'", resolved["num"])
	}
}

func TestResolveParams_Secrets(t *testing.T) {
	ctx := NewContext("wf", "desc", "t1", "manual")
	params := map[string]interface{}{
		"headers": map[string]interface{}{"Authorization": "Bearer {{ secret.token }}"},
		"args":    []interface{}{"{{secret.token}}"},
	}

	if _, err := ResolveParams(params, ctx); err == nil || !strings.Contains(err.Error(), "'token'") {
		t.Errorf("expected an error naming the secret without a resolver, got %v", err)
	}

	// The value itself looks like a template and must come out untouched.
	ctx.SecretResolver = func(name string) (string, error) { return "{{workflow.name}}", nil }
	resolved, err := ResolveParams(params, ctx)
	if err != nil {
		t.Fatal(err)
	}
	if got := resolved["headers"].(map[string]interface{})["Authorization"]; got != "Bearer {{workflow.name}}" {
		t.Errorf("unexpected header: %v", got)
	}
	if got := resolved["args"].([]interface{})[0]; got != "{{workflow.name}}" {
		t.Errorf("unexpected arg: %v", got)
	}
}

func TestValidateTemplateRefs(t *testing.T) {
	params := map[string]interface{}{
		"url": "http://example.com/{{task.step1.output}}",
	}

	warnings := ValidateTemplateRefs(params, []string{"step1"})
	if len(warnings) != 0 {
		t.Errorf("expected no warnings, got %v", warnings)
	}

	warnings = ValidateTemplateRefs(params, []string{})
	if len(warnings) != 1 {
		t.Errorf("expected 1 warning, got %v", warnings)
	}
}

func TestResolve_TaskJSON(t *testing.T) {
	ctx := NewContext("wf", "desc", "t1", "manual")
	ctx.SetTaskResult("obj", &providers.TaskResult{Output: `
		{
			"severity": "high", "id": 12345678901234567890, "score": 1.50, "ok": true, "none": null,
			"text": "a \"b\" <c> é\n{{workflow.name}}",
			"z": { "b": [ 1, "<x>" ], "a": {} },
			"items": [ { "name": "first" }, [ "x", "y" ] ],
			"0": "zero key"
		}
	`})
	ctx.SetTaskResult("arr", &providers.TaskResult{Output: `["a", "b"]`})
	ctx.SetTaskResult("scalar", &providers.TaskResult{Output: `"high"`})
	ctx.SetTaskResult("text", &providers.TaskResult{Output: "SECRET-OUTPUT"})
	ctx.SetTaskResult("trailing", &providers.TaskResult{Output: `{"severity": "high"} SECRET-OUTPUT`})
	ctx.SetTaskResult("empty", &providers.TaskResult{})
	ctx.SetTaskResult("nil", nil)

	for expr, want := range map[string]string{
		"task.obj.json.severity":     "high",
		"task.obj.json.id":           "12345678901234567890",
		"task.obj.json.score":        "1.50",
		"task.obj.json.ok":           "true",
		"task.obj.json.none":         "",
		"task.obj.json.text":         "a \"b\" <c> é\n{{workflow.name}}",
		"task.obj.json.z":            `{"b":[1,"<x>"],"a":{}}`,
		"task.obj.json.z.b":          `[1,"<x>"]`,
		"task.obj.json.items.0.name": "first",
		"task.obj.json.items.1.1":    "y",
		"task.obj.json.0":            "zero key",
		"task.arr.json.1":            "b",
	} {
		if got := ctx.Resolve("<{{ " + expr + " }}>"); got != "<"+want+">" {
			t.Errorf("%s: expected %q, got %q", expr, want, got)
		}
		if got, err := ctx.Lookup(expr); err != nil || got != want {
			t.Errorf("Lookup(%s): expected %q, got %q, %v", expr, want, got, err)
		}
	}

	for _, expr := range []string{
		"task.obj.json.missing",
		"task.obj.json.severity.deeper",
		"task.obj.json.none.deeper",
		"task.obj.json.items.2",
		"task.obj.json.items.-1",
		"task.obj.json.items.name",
		"task.obj.json.items.99999999999999999999999",
		"task.obj.json.",
		"task.obj.json",
		"task.scalar.json.severity",
		"task.text.json.severity",
		"task.trailing.json.severity",
		"task.empty.json.severity",
		"task.nil.json.severity",
		"task.ghost.json.severity",
	} {
		if got := ctx.Resolve("{{" + expr + "}}"); got != "{{"+expr+"}}" {
			t.Errorf("%s: expected unchanged placeholder, got %q", expr, got)
		}
		if got, err := ctx.Lookup(expr); err == nil {
			t.Errorf("Lookup(%s): expected an error, got %q", expr, got)
		} else if strings.Contains(err.Error(), "SECRET") || strings.Contains(err.Error(), "high") {
			t.Errorf("Lookup(%s): error contains the output: %v", expr, err)
		}
	}
}

func TestLookup_MissingMetadata(t *testing.T) {
	ctx := NewContext("wf", "desc", "t1", "manual")
	ctx.SetTaskResult("a", &providers.TaskResult{Metadata: map[string]string{"empty": ""}})

	if got, err := ctx.Lookup("task.a.metadata.empty"); err != nil || got != "" {
		t.Errorf("expected an empty value, got %q, %v", got, err)
	}
	if _, err := ctx.Lookup("task.a.metadata.missing"); err == nil {
		t.Error("expected an error for a metadata key that is not set")
	}
	// Params keep resolving it to an empty text.
	if got := ctx.Resolve("<{{task.a.metadata.missing}}>"); got != "<>" {
		t.Errorf("expected '<>', got %q", got)
	}
}
