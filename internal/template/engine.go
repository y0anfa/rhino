package template

import (
	"fmt"
	"os"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/y0anfa/rhino/internal/providers"
)

var templateRegex = regexp.MustCompile(`\{\{([^}]+)\}\}`)

// SecretResolver looks up a secret by name. Its error is shown to the user, so it
// must name the secret and never contain a value.
type SecretResolver func(name string) (string, error)

// Context is safe for concurrent use: a workflow shares one context across tasks
// that run in parallel, so results are written while siblings resolve their params.
type Context struct {
	WorkflowName   string
	WorkflowDesc   string
	TriggerName    string
	TriggerType    string
	RunID          string
	RunError       string
	Inputs         map[string]string
	TaskResults    map[string]*providers.TaskResult
	SecretResolver SecretResolver

	mu sync.RWMutex
}

func NewContext(workflowName, workflowDesc, triggerName, triggerType string) *Context {
	return &Context{
		WorkflowName: workflowName,
		WorkflowDesc: workflowDesc,
		TriggerName:  triggerName,
		TriggerType:  triggerType,
		TaskResults:  make(map[string]*providers.TaskResult),
	}
}

func (c *Context) SetTaskResult(taskName string, result *providers.TaskResult) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.TaskResults[taskName] = result
}

// SetRunError records the workflow failure so notifications can reference it
// as {{workflow.error}}.
func (c *Context) SetRunError(err error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if err == nil {
		c.RunError = ""
		return
	}
	c.RunError = err.Error()
}

func (c *Context) runError() string {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.RunError
}

func (c *Context) taskResult(taskName string) (*providers.TaskResult, bool) {
	c.mu.RLock()
	defer c.mu.RUnlock()
	result, ok := c.TaskResults[taskName]
	return result, ok
}

// Resolve expands the template expressions in input. Expressions that cannot be
// resolved, secrets included, are left as they are.
func (c *Context) Resolve(input string) string {
	resolved, _ := c.resolveString(input)
	return resolved
}

// resolveString expands input in a single pass, so expressions inside a resolved
// value are not expanded. It reports the first secret that cannot be resolved.
func (c *Context) resolveString(input string) (string, error) {
	var secretErr error
	resolved := templateRegex.ReplaceAllStringFunc(input, func(match string) string {
		expr := strings.TrimSpace(match[2 : len(match)-2])
		if name, ok := strings.CutPrefix(expr, "secret."); ok {
			val, err := c.resolveSecret(name)
			if err != nil {
				if secretErr == nil {
					secretErr = err
				}
				return match
			}
			return val
		}
		if val, ok := c.resolve(expr); ok {
			return val
		}
		return match
	})
	return resolved, secretErr
}

func (c *Context) resolveSecret(name string) (string, error) {
	if c.SecretResolver == nil {
		return "", fmt.Errorf("cannot resolve secret '%s': no secret store configured", name)
	}
	return c.SecretResolver(name)
}

func (c *Context) resolve(expr string) (string, bool) {
	switch {
	case strings.HasPrefix(expr, "env."):
		key := expr[4:]
		return os.Getenv(key), true

	case strings.HasPrefix(expr, "task."):
		return c.resolveTaskExpr(expr[5:])

	case strings.HasPrefix(expr, "input."):
		val, ok := c.Inputs[expr[6:]]
		return val, ok

	case expr == "workflow.name":
		return c.WorkflowName, true
	case expr == "workflow.description":
		return c.WorkflowDesc, true

	case expr == "workflow.error":
		return c.runError(), true

	case expr == "trigger.name":
		return c.TriggerName, true
	case expr == "trigger.type":
		return c.TriggerType, true

	case expr == "run.id":
		return c.RunID, true

	case expr == "timestamp":
		return time.Now().UTC().Format(time.RFC3339), true
	case expr == "date":
		return time.Now().UTC().Format("2006-01-02"), true
	}

	return "", false
}

func (c *Context) resolveTaskExpr(expr string) (string, bool) {
	// expr is like "TASKNAME.output" or "TASKNAME.metadata.KEY"
	parts := strings.SplitN(expr, ".", 2)
	if len(parts) < 2 {
		return "", false
	}
	taskName := parts[0]
	field := parts[1]

	result, ok := c.taskResult(taskName)
	if !ok || result == nil {
		return "", false
	}

	switch {
	case field == "output":
		return strings.TrimSpace(result.Output), true
	case strings.HasPrefix(field, "metadata."):
		key := field[9:]
		if val, ok := result.Metadata[key]; ok {
			return val, true
		}
		return "", true
	}

	return "", false
}

// ResolveParams returns a copy of params with template expressions expanded. It
// fails when a referenced secret cannot be resolved, so that a provider never
// receives the placeholder in place of the credential.
func ResolveParams(params map[string]interface{}, ctx *Context) (map[string]interface{}, error) {
	resolved := make(map[string]interface{}, len(params))
	for k, v := range params {
		val, err := resolveValue(v, ctx)
		if err != nil {
			return nil, err
		}
		resolved[k] = val
	}
	return resolved, nil
}

func resolveValue(v interface{}, ctx *Context) (interface{}, error) {
	switch val := v.(type) {
	case string:
		return ctx.resolveString(val)
	case []interface{}:
		result := make([]interface{}, len(val))
		for i, item := range val {
			resolved, err := resolveValue(item, ctx)
			if err != nil {
				return nil, err
			}
			result[i] = resolved
		}
		return result, nil
	case map[string]interface{}:
		return ResolveParams(val, ctx)
	default:
		return v, nil
	}
}

func ValidateTemplateRefs(params map[string]interface{}, priorTasks []string) []string {
	var warnings []string
	for _, v := range params {
		warnings = append(warnings, validateValueRefs(v, priorTasks)...)
	}
	return warnings
}

func validateValueRefs(v interface{}, priorTasks []string) []string {
	var warnings []string
	s, ok := v.(string)
	if !ok {
		return nil
	}

	matches := templateRegex.FindAllStringSubmatch(s, -1)
	for _, match := range matches {
		expr := strings.TrimSpace(match[1])
		if strings.HasPrefix(expr, "task.") {
			parts := strings.SplitN(expr[5:], ".", 2)
			if len(parts) >= 1 {
				taskName := parts[0]
				found := false
				for _, pt := range priorTasks {
					if pt == taskName {
						found = true
						break
					}
				}
				if !found {
					warnings = append(warnings, fmt.Sprintf("template ref '{{%s}}' references task '%s' not in a prior order group", expr, taskName))
				}
			}
		}
	}
	return warnings
}
