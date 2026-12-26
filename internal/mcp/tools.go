package mcp

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	sdk "github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/y0anfa/rhino/internal/config"
	"github.com/y0anfa/rhino/internal/models"
	"github.com/y0anfa/rhino/internal/store"
)

const (
	// maxWaitSeconds stays below the 60 second request timeout that is common
	// among MCP clients. The run_workflow schema and docs/mcp.md state it too.
	maxWaitSeconds = 50

	defaultRunLimit = 20
	maxRunLimit     = 100

	// maxTextBytes caps each output and error returned to the client, so a
	// chatty task cannot flood the assistant's context.
	maxTextBytes = 4000
)

var errNoStore = errors.New("the run history store is unavailable, so runs cannot be looked up; see the rhino mcp log on stderr for the cause")

type listWorkflowsInput struct{}

type listWorkflowsOutput struct {
	Workflows []workflowEntry `json:"workflows"`
}

type workflowEntry struct {
	Name        string                  `json:"name"`
	Description string                  `json:"description,omitempty"`
	Inputs      map[string]models.Input `json:"inputs,omitempty"`
	Valid       bool                    `json:"valid"`
	Error       string                  `json:"error,omitempty" jsonschema:"why the workflow is invalid and cannot run"`
}

type describeWorkflowInput struct {
	Name string `json:"name" jsonschema:"workflow name as returned by list_workflows"`
}

type describeWorkflowOutput struct {
	Name        string                  `json:"name"`
	Description string                  `json:"description,omitempty"`
	Trigger     models.Trigger          `json:"trigger"`
	Settings    models.Settings         `json:"settings"`
	Inputs      map[string]models.Input `json:"inputs,omitempty"`
	Tasks       []taskEntry             `json:"tasks"`
	Order       [][]string              `json:"order" jsonschema:"groups of tasks; groups run in sequence, tasks within a group in parallel"`
}

// taskEntry leaves out the task's params, which may hold credentials.
type taskEntry struct {
	Name            string   `json:"name"`
	Description     string   `json:"description,omitempty"`
	Provider        string   `json:"provider"`
	Condition       string   `json:"condition,omitempty"`
	ContinueOnError bool     `json:"continue_on_error,omitempty"`
	DependsOn       []string `json:"depends_on,omitempty"`
}

type runWorkflowInput struct {
	Name        string      `json:"name" jsonschema:"workflow name as returned by list_workflows"`
	Inputs      inputValues `json:"inputs,omitempty" jsonschema:"values for the inputs the workflow declares"`
	WaitSeconds int         `json:"wait_seconds,omitempty" jsonschema:"seconds to wait for the run to finish, from 0 (the default, do not wait) to 50"`
}

// inputValues keeps numbers as they were written: decoded as float64, 1000000
// would reach the workflow as 1e+06.
type inputValues map[string]any

func (v *inputValues) UnmarshalJSON(data []byte) error {
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.UseNumber()
	return dec.Decode((*map[string]any)(v))
}

type runWorkflowOutput struct {
	RunID    string          `json:"run_id"`
	Workflow string          `json:"workflow"`
	Status   store.RunStatus `json:"status" jsonschema:"running, success or failed"`
	Error    string          `json:"error,omitempty"`
	Note     string          `json:"note,omitempty"`
}

type getRunInput struct {
	RunID string `json:"run_id" jsonschema:"run ID as returned by run_workflow or list_runs"`
}

type getRunOutput struct {
	runEntry
	Tasks []taskRunEntry `json:"tasks" jsonschema:"tasks that finished or were skipped; a task still in progress is not listed"`
}

type runEntry struct {
	RunID       string          `json:"run_id"`
	Workflow    string          `json:"workflow"`
	Status      store.RunStatus `json:"status" jsonschema:"running, success or failed"`
	TriggerType string          `json:"trigger_type,omitempty" jsonschema:"trigger type the workflow declares"`
	StartedAt   time.Time       `json:"started_at"`
	CompletedAt *time.Time      `json:"completed_at,omitempty"`
	Error       string          `json:"error,omitempty"`
}

type taskRunEntry struct {
	Name            string           `json:"name"`
	Provider        string           `json:"provider"`
	Status          store.TaskStatus `json:"status" jsonschema:"success, failed or skipped"`
	DurationMs      int64            `json:"duration_ms"`
	Retries         int              `json:"retries,omitempty"`
	Error           string           `json:"error,omitempty"`
	Output          string           `json:"output,omitempty"`
	OutputTruncated bool             `json:"output_truncated,omitempty"`
}

type listRunsInput struct {
	Workflow string `json:"workflow,omitempty" jsonschema:"only runs of this workflow"`
	Status   string `json:"status,omitempty" jsonschema:"only runs with this status: running, success or failed"`
	Limit    int    `json:"limit,omitempty" jsonschema:"most runs to return, from 1 to 100; default 20"`
}

type listRunsOutput struct {
	Runs []runEntry `json:"runs"`
}

// addTools registers the tools. There is deliberately none that approves or
// rejects an approval gate: an agent must not pass its own gate.
func (s *Server) addTools() {
	readOnly := &sdk.ToolAnnotations{ReadOnlyHint: true}

	sdk.AddTool(s.mcp, &sdk.Tool{
		Name:        "list_workflows",
		Description: "List the available workflows with their description and declared inputs. Invalid workflow files are listed with the reason.",
		Annotations: readOnly,
	}, s.listWorkflows)
	sdk.AddTool(s.mcp, &sdk.Tool{
		Name:        "describe_workflow",
		Description: "Show a workflow's trigger, settings, inputs, tasks and execution order. Task params are left out because they may hold credentials.",
		Annotations: readOnly,
	}, s.describeWorkflow)
	sdk.AddTool(s.mcp, &sdk.Tool{
		Name: "run_workflow",
		Description: fmt.Sprintf("Start a workflow run in the background and return its run_id. "+
			"With wait_seconds (at most %d), return the outcome if the run finishes in time, and status running otherwise; the run continues either way. "+
			"Use get_run for progress and task output.", maxWaitSeconds),
	}, s.runWorkflow)
	sdk.AddTool(s.mcp, &sdk.Tool{
		Name:        "get_run",
		Description: "Show a run's status and error, and the status, duration, error and output of its tasks. Long text is truncated and marked.",
		Annotations: readOnly,
	}, s.getRun)
	sdk.AddTool(s.mcp, &sdk.Tool{
		Name:        "list_runs",
		Description: "List recent runs, newest first, optionally filtered by workflow and status.",
		Annotations: readOnly,
	}, s.listRuns)
}

func (s *Server) listWorkflows(ctx context.Context, _ *sdk.CallToolRequest, _ listWorkflowsInput) (*sdk.CallToolResult, listWorkflowsOutput, error) {
	names, err := s.workflowNames()
	if err != nil {
		return nil, listWorkflowsOutput{}, err
	}

	out := listWorkflowsOutput{Workflows: make([]workflowEntry, 0, len(names))}
	for _, name := range names {
		entry := workflowEntry{Name: name, Valid: true}
		wf, err := models.LoadWorkflow(name)
		if err == nil {
			entry.Description = wf.Description
			entry.Inputs = wf.Inputs
			err = wf.Validate()
		}
		if err != nil {
			entry.Valid = false
			entry.Error = definitionError(err)
		}
		out.Workflows = append(out.Workflows, entry)
	}
	return nil, out, nil
}

func (s *Server) describeWorkflow(ctx context.Context, _ *sdk.CallToolRequest, in describeWorkflowInput) (*sdk.CallToolResult, describeWorkflowOutput, error) {
	wf, err := s.loadWorkflow(in.Name)
	if err != nil {
		return nil, describeWorkflowOutput{}, err
	}

	out := describeWorkflowOutput{
		Name:        in.Name,
		Description: wf.Description,
		Trigger:     wf.Trigger,
		Settings:    wf.Settings,
		Inputs:      wf.Inputs,
		Order:       wf.Order,
		Tasks:       make([]taskEntry, 0, len(wf.Tasks)),
	}
	for _, t := range wf.Tasks {
		out.Tasks = append(out.Tasks, taskEntry{
			Name:            t.Name,
			Description:     t.Description,
			Provider:        t.Provider,
			Condition:       t.Condition,
			ContinueOnError: t.ContinueOnError,
			DependsOn:       t.DependsOn,
		})
	}
	return nil, out, nil
}

func (s *Server) runWorkflow(ctx context.Context, _ *sdk.CallToolRequest, in runWorkflowInput) (*sdk.CallToolResult, runWorkflowOutput, error) {
	if in.WaitSeconds < 0 || in.WaitSeconds > maxWaitSeconds {
		return nil, runWorkflowOutput{}, fmt.Errorf("wait_seconds must be between 0 and %d, got %d", maxWaitSeconds, in.WaitSeconds)
	}
	wf, err := s.loadWorkflow(in.Name)
	if err != nil {
		return nil, runWorkflowOutput{}, err
	}
	inputs := models.InputsFromMap(in.Inputs)
	if err := wf.CheckInputs(inputs, true); err != nil {
		return nil, runWorkflowOutput{}, err
	}

	id, r := s.startRun(in.Name, wf, inputs)
	if in.WaitSeconds > 0 {
		timer := time.NewTimer(time.Duration(in.WaitSeconds) * time.Second)
		defer timer.Stop()
		select {
		case <-r.done:
		case <-timer.C:
		case <-ctx.Done():
		case <-s.runCtx.Done():
		}
	}

	status, runErr := r.outcome()
	if errors.Is(runErr, models.ErrTooManyRuns) {
		return nil, runWorkflowOutput{}, fmt.Errorf("the run was not started: %w", runErr)
	}
	out := runWorkflowOutput{RunID: id, Workflow: in.Name, Status: status}
	if runErr != nil {
		out.Error, _ = truncate(runErr.Error())
	}
	if store.Global() == nil {
		out.Note = "The run history store is unavailable: this run is not recorded and get_run cannot report on it."
	}
	return nil, out, nil
}

func (s *Server) getRun(ctx context.Context, _ *sdk.CallToolRequest, in getRunInput) (*sdk.CallToolResult, getRunOutput, error) {
	st := store.Global()
	if st == nil {
		return nil, getRunOutput{}, errNoStore
	}

	// Looked up before the store: a run is only forgotten once it is recorded,
	// so this order cannot miss a run that finishes in between.
	started := s.lookupRun(in.RunID)
	rec, err := st.GetRun(in.RunID)
	if err != nil {
		if started == nil {
			return nil, getRunOutput{}, err
		}
		status, runErr := started.outcome()
		out := getRunOutput{
			runEntry: runEntry{RunID: in.RunID, Workflow: started.workflow, Status: status, StartedAt: started.startedAt},
			Tasks:    []taskRunEntry{},
		}
		if runErr != nil {
			out.Error, _ = truncate(runErr.Error())
		}
		return nil, out, nil
	}

	tasks, err := st.GetTaskExecutions(in.RunID)
	if err != nil {
		return nil, getRunOutput{}, fmt.Errorf("failed to read the tasks of run '%s': %w", in.RunID, err)
	}
	out := getRunOutput{runEntry: newRunEntry(rec), Tasks: make([]taskRunEntry, 0, len(tasks))}
	for _, t := range tasks {
		entry := taskRunEntry{
			Name:       t.TaskName,
			Provider:   t.Provider,
			Status:     t.Status,
			DurationMs: t.DurationMs,
			Retries:    t.Retries,
		}
		entry.Error, _ = truncate(t.Error)
		entry.Output, entry.OutputTruncated = truncate(t.Output)
		out.Tasks = append(out.Tasks, entry)
	}
	return nil, out, nil
}

func (s *Server) listRuns(ctx context.Context, _ *sdk.CallToolRequest, in listRunsInput) (*sdk.CallToolResult, listRunsOutput, error) {
	filter := store.RunFilter{WorkflowName: s.recordedName(in.Workflow), Status: store.RunStatus(in.Status), Limit: in.Limit}
	switch filter.Status {
	case "", store.RunStatusRunning, store.RunStatusSuccess, store.RunStatusFailed:
	default:
		return nil, listRunsOutput{}, fmt.Errorf("invalid status '%s': must be running, success, or failed", in.Status)
	}
	if filter.Limit == 0 {
		filter.Limit = defaultRunLimit
	}
	if filter.Limit < 1 || filter.Limit > maxRunLimit {
		return nil, listRunsOutput{}, fmt.Errorf("limit must be between 1 and %d, got %d", maxRunLimit, in.Limit)
	}

	st := store.Global()
	if st == nil {
		return nil, listRunsOutput{}, errNoStore
	}
	runs, err := st.ListRuns(filter)
	if err != nil {
		return nil, listRunsOutput{}, fmt.Errorf("failed to list runs: %w", err)
	}
	out := listRunsOutput{Runs: make([]runEntry, 0, len(runs))}
	for _, r := range runs {
		out.Runs = append(out.Runs, newRunEntry(r))
	}
	return nil, out, nil
}

// workflowNames lists the workflow files. Loading the config first surfaces its
// error, which ListWorkflows hides; the lock is there because config caches it
// without one and tool calls run concurrently.
func (s *Server) workflowNames() ([]string, error) {
	s.configMu.Lock()
	_, err := config.Load()
	s.configMu.Unlock()
	if err != nil {
		return nil, err
	}
	names, err := models.ListWorkflows()
	if err != nil {
		return nil, fmt.Errorf("failed to list workflows: %w", err)
	}
	// x.yaml and x.yml share a name.
	return slices.Compact(names), nil
}

// loadWorkflow loads and validates a workflow. The name comes from a model and
// LoadWorkflow joins it into a path, so only listed names are accepted:
// "../x" would leave the workflows folder.
func (s *Server) loadWorkflow(name string) (models.Workflow, error) {
	names, err := s.workflowNames()
	if err != nil {
		return models.Workflow{}, err
	}
	if !slices.Contains(names, name) {
		return models.Workflow{}, fmt.Errorf("workflow '%s' not found; list_workflows returns the available names", name)
	}
	wf, err := models.LoadWorkflow(name)
	if err == nil {
		err = wf.Validate()
	}
	if err != nil {
		return models.Workflow{}, fmt.Errorf("workflow '%s' is invalid: %s", name, definitionError(err))
	}
	return wf, nil
}

// recordedName maps a listed workflow name, which is its file name, to the name
// inside the file, under which its runs are recorded. Other names are kept, so
// the runs of a deleted workflow can still be found.
func (s *Server) recordedName(name string) string {
	names, err := s.workflowNames()
	if err != nil || !slices.Contains(names, name) {
		return name
	}
	wf, err := models.LoadWorkflow(name)
	if err != nil || wf.Name == "" {
		return name
	}
	return wf.Name
}

// definitionError describes why a workflow file is invalid. Providers quote a
// malformed URL in full, and a webhook URL is a credential, so it is removed.
func definitionError(err error) string {
	msg := err.Error()
	var urlErr *url.Error
	if errors.As(err, &urlErr) && urlErr.URL != "" {
		quoted := strconv.Quote(urlErr.URL)
		msg = strings.ReplaceAll(msg, quoted[1:len(quoted)-1], "[redacted]")
		msg = strings.ReplaceAll(msg, urlErr.URL, "[redacted]")
	}
	return msg
}

func newRunEntry(r *store.WorkflowRun) runEntry {
	entry := runEntry{
		RunID:       r.ID,
		Workflow:    r.WorkflowName,
		Status:      r.Status,
		TriggerType: r.TriggerType,
		StartedAt:   r.StartedAt,
	}
	if !r.CompletedAt.IsZero() {
		entry.CompletedAt = &r.CompletedAt
	}
	entry.Error, _ = truncate(r.Error)
	return entry
}

// truncate shortens text to maxTextBytes without splitting a character, and
// says so in the text itself.
func truncate(text string) (string, bool) {
	if len(text) <= maxTextBytes {
		return text, false
	}
	end := maxTextBytes
	for end > 0 && !utf8.RuneStart(text[end]) {
		end--
	}
	return fmt.Sprintf("%s\n[truncated: showing the first %d of %d bytes]", text[:end], end, len(text)), true
}
