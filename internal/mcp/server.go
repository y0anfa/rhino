// Package mcp serves Rhino's workflows and run history over the Model Context
// Protocol, so that AI assistants can discover and run workflows.
package mcp

import (
	"context"
	"errors"
	"sync"
	"time"

	sdk "github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/y0anfa/rhino/internal/logger"
	"github.com/y0anfa/rhino/internal/models"
	"github.com/y0anfa/rhino/internal/store"
	"go.uber.org/zap"
)

const (
	// shutdownGrace is how long active runs may continue after the client
	// disconnects, before they are cancelled.
	shutdownGrace = 10 * time.Second
	// cancelTimeout is how long to wait for cancelled runs to be recorded.
	cancelTimeout = 5 * time.Second
)

const instructions = `Rhino runs workflows defined in YAML files. Use list_workflows to find one, ` +
	`describe_workflow to see what it does, and run_workflow to start it. ` +
	`Follow a run with get_run. A run waiting at an approval gate stays "running" until ` +
	`a person decides on it outside of this server; ask the user, do not try to pass the gate yourself.`

// Server exposes Rhino as MCP tools and owns the runs started through them.
type Server struct {
	mcp   *sdk.Server
	grace time.Duration

	// runCtx is the parent of every run. It is independent of the tool calls,
	// so a run outlives the call that started it.
	runCtx     context.Context
	cancelRuns context.CancelFunc
	wg         sync.WaitGroup

	configMu sync.Mutex

	runsMu sync.Mutex
	runs   map[string]*run
}

// run is a workflow run started by this server. The outcome is set before done
// is closed.
type run struct {
	workflow  string
	startedAt time.Time
	done      chan struct{}
	err       error
}

func NewServer(version string) *Server {
	ctx, cancel := context.WithCancel(context.Background())
	s := &Server{
		mcp: sdk.NewServer(
			&sdk.Implementation{Name: "rhino", Version: version},
			&sdk.ServerOptions{Instructions: instructions, Capabilities: &sdk.ServerCapabilities{}},
		),
		grace:      shutdownGrace,
		runCtx:     ctx,
		cancelRuns: cancel,
		runs:       make(map[string]*run),
	}
	s.addTools()
	return s
}

// Serve handles one client until it disconnects, then lets active runs finish
// for a bounded time and cancels the rest so that they are recorded as failed.
// Cancelling ctx skips that wait: whoever asks the process to stop may kill it
// moments later. A server cannot be reused after Serve returns.
func (s *Server) Serve(ctx context.Context, t sdk.Transport) error {
	// The session only closes once its tool calls return, so runs have to be
	// cancelled first to release the calls waiting for them.
	stop := context.AfterFunc(ctx, s.cancelRuns)
	defer stop()

	err := s.mcp.Run(ctx, t)
	s.drain()
	if ctx.Err() != nil && errors.Is(err, ctx.Err()) {
		return nil
	}
	return err
}

func (s *Server) drain() {
	idle := make(chan struct{})
	go func() {
		s.wg.Wait()
		close(idle)
	}()

	select {
	case <-idle:
		return
	case <-s.runCtx.Done():
	case <-time.After(s.grace):
		logger.Warn("cancelling workflow runs that are still active after the client disconnected")
		s.cancelRuns()
	}

	select {
	case <-idle:
	case <-time.After(cancelTimeout):
		logger.Error("some cancelled workflow runs did not stop in time")
	}
}

// startRun runs the workflow in the background and returns its run ID.
func (s *Server) startRun(name string, wf models.Workflow, inputs map[string]string) (string, *run) {
	id := store.NewID()
	r := &run{workflow: wf.Name, startedAt: time.Now(), done: make(chan struct{})}
	s.runsMu.Lock()
	s.runs[id] = r
	s.runsMu.Unlock()

	ctx := models.WithInputs(models.WithRunID(s.runCtx, id), inputs)
	s.wg.Add(1)
	go func() {
		defer s.wg.Done()
		_, err := wf.Run(ctx)
		if err != nil {
			logger.Error("workflow execution failed", zap.String("workflow", name), zap.String("run_id", id), zap.Error(err))
		}
		r.err = err
		close(r.done)
		s.forgetRecorded(id)
	}()
	return id, r
}

// forgetRecorded drops a finished run once the history store has it. A run that
// never got there, such as one rejected by max-concurrent-runs, is kept so that
// get_run can still explain what happened to the ID it was given.
func (s *Server) forgetRecorded(id string) {
	st := store.Global()
	if st == nil {
		return
	}
	if _, err := st.GetRun(id); err != nil {
		return
	}
	s.runsMu.Lock()
	delete(s.runs, id)
	s.runsMu.Unlock()
}

func (s *Server) lookupRun(id string) *run {
	s.runsMu.Lock()
	defer s.runsMu.Unlock()
	return s.runs[id]
}

// outcome reports the run's current status, and its error if it failed.
func (r *run) outcome() (store.RunStatus, error) {
	select {
	case <-r.done:
		if r.err != nil {
			return store.RunStatusFailed, r.err
		}
		return store.RunStatusSuccess, nil
	default:
		return store.RunStatusRunning, nil
	}
}
