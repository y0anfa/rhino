package cmd

import (
	"bufio"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/y0anfa/rhino/internal/store"
)

const mcpTestWorkflow = `name: %s
settings:
  max-tries: 1
  timeout: 20s
trigger:
  name: t1
  type: manual
tasks:
  - name: work
    provider: %s
    params:
      %s
order:
  - [work]
`

// mcpProcess is the built binary running `rhino mcp`, driven over its pipes.
type mcpProcess struct {
	cmd    *exec.Cmd
	stdin  io.WriteCloser
	stdout io.ReadCloser
	stderr io.ReadCloser
	lines  *bufio.Scanner
	dbPath string
	nextID int
}

func startMCP(t *testing.T) *mcpProcess {
	t.Helper()
	dir := t.TempDir()
	bin := filepath.Join(dir, "rhino")
	if out, err := exec.Command("go", "build", "-o", bin, "..").CombinedOutput(); err != nil {
		t.Fatalf("build failed: %v\n%s", err, out)
	}
	wfDir := filepath.Join(dir, "workflows")
	if err := os.MkdirAll(wfDir, 0755); err != nil {
		t.Fatal(err)
	}
	for name, task := range map[string][2]string{
		"echo":  {"shell", `{command: echo, args: ["hi"]}`},
		"short": {"shell", `{command: sleep, args: ["1"]}`},
		"long":  {"shell", `{command: sleep, args: ["15"]}`},
		"gate":  {"approval", `message: "deploy?"`},
	} {
		content := fmt.Sprintf(mcpTestWorkflow, name, task[0], task[1])
		if err := os.WriteFile(filepath.Join(wfDir, name+".yaml"), []byte(content), 0644); err != nil {
			t.Fatal(err)
		}
	}

	p := &mcpProcess{cmd: exec.Command(bin, "mcp"), dbPath: filepath.Join(dir, ".rhino", "history.db")}
	p.cmd.Dir = dir
	p.cmd.Env = append(os.Environ(),
		"HOME="+dir,
		"RHINO_CONFIG="+filepath.Join(dir, "config.yaml"),
		"RHINO_WORKFLOWS_DIR="+wfDir,
		"RHINO_APPROVALS_DIR="+filepath.Join(dir, "approvals"),
	)
	var err error
	if p.stdin, err = p.cmd.StdinPipe(); err != nil {
		t.Fatal(err)
	}
	if p.stdout, err = p.cmd.StdoutPipe(); err != nil {
		t.Fatal(err)
	}
	if p.stderr, err = p.cmd.StderrPipe(); err != nil {
		t.Fatal(err)
	}
	if err := p.cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { p.cmd.Process.Kill() })
	p.lines = bufio.NewScanner(p.stdout)
	p.lines.Buffer(nil, 1<<20)

	p.request(t, "initialize", `{"protocolVersion":"2025-06-18","capabilities":{},"clientInfo":{"name":"test","version":"0"}}`)
	p.send(t, `{"jsonrpc":"2.0","method":"notifications/initialized"}`)
	return p
}

func (p *mcpProcess) send(t *testing.T, msg string) {
	t.Helper()
	if _, err := io.WriteString(p.stdin, msg+"\n"); err != nil {
		t.Fatal(err)
	}
}

// request returns the response's result. Any line that is not the expected
// JSON-RPC response fails the test.
func (p *mcpProcess) request(t *testing.T, method, params string) json.RawMessage {
	t.Helper()
	p.nextID++
	p.send(t, fmt.Sprintf(`{"jsonrpc":"2.0","id":%d,"method":%q,"params":%s}`, p.nextID, method, params))
	if !p.lines.Scan() {
		t.Fatalf("no response to %s: %v", method, p.lines.Err())
	}
	var resp struct {
		JSONRPC string          `json:"jsonrpc"`
		ID      int             `json:"id"`
		Result  json.RawMessage `json:"result"`
	}
	if err := json.Unmarshal(p.lines.Bytes(), &resp); err != nil || resp.JSONRPC != "2.0" || resp.ID != p.nextID || resp.Result == nil {
		t.Fatalf("stdout is not the response to %s: %s", method, p.lines.Text())
	}
	return resp.Result
}

func (p *mcpProcess) run(t *testing.T, workflow string, wait int) (runID, status string) {
	t.Helper()
	result := p.request(t, "tools/call", fmt.Sprintf(`{"name":"run_workflow","arguments":{"name":%q,"wait_seconds":%d}}`, workflow, wait))
	var out struct {
		StructuredContent struct {
			RunID  string `json:"run_id"`
			Status string `json:"status"`
		} `json:"structuredContent"`
	}
	if err := json.Unmarshal(result, &out); err != nil || out.StructuredContent.RunID == "" {
		t.Fatalf("unexpected result: %s", result)
	}
	return out.StructuredContent.RunID, out.StructuredContent.Status
}

func (p *mcpProcess) waitExit(t *testing.T) {
	t.Helper()
	done := make(chan error, 1)
	go func() { done <- p.cmd.Wait() }()
	select {
	case err := <-done:
		if err != nil {
			t.Errorf("rhino mcp did not exit cleanly: %v", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("rhino mcp did not exit")
	}
}

func (p *mcpProcess) assertStatus(t *testing.T, runID string, want store.RunStatus) {
	t.Helper()
	s, err := store.NewSQLiteStore(p.dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	run, err := s.GetRun(runID)
	if err != nil {
		t.Fatal(err)
	}
	if run.Status != want {
		t.Errorf("expected the run to be recorded as %s, got %s (%s)", want, run.Status, run.Error)
	}
}

func TestMCP_StdoutCarriesOnlyProtocol(t *testing.T) {
	p := startMCP(t)
	stderr := make(chan string, 1)
	go func() {
		out, _ := io.ReadAll(p.stderr)
		stderr <- string(out)
	}()

	p.request(t, "tools/list", `{}`)
	if _, status := p.run(t, "echo", 10); status != "success" {
		t.Errorf("expected success, got %s", status)
	}
	gateID, status := p.run(t, "gate", 1)
	if status != "running" {
		t.Errorf("expected the gate to hold the run, got %s", status)
	}

	if err := p.cmd.Process.Signal(syscall.SIGTERM); err != nil {
		t.Fatal(err)
	}
	if p.lines.Scan() {
		t.Errorf("unexpected output on stdout: %s", p.lines.Text())
	}
	logs := <-stderr
	p.waitExit(t)
	if !strings.Contains(logs, "[APPROVAL REQUIRED] deploy?") || !strings.Contains(logs, "task execution succeeded") {
		t.Errorf("expected the approval notice and the logs on stderr, got:\n%s", logs)
	}
	p.assertStatus(t, gateID, store.RunStatusFailed)
}

// A client that dies closes all three pipes. Logging to the closed stderr must
// not kill the process before the run is recorded.
func TestMCP_ClientGone(t *testing.T) {
	p := startMCP(t)
	runID, _ := p.run(t, "short", 0)
	p.stdout.Close()
	p.stderr.Close()
	p.stdin.Close()
	p.waitExit(t)
	p.assertStatus(t, runID, store.RunStatusSuccess)
}

// Clients close stdin and send SIGTERM soon after.
func TestMCP_SignalDuringGrace(t *testing.T) {
	p := startMCP(t)
	runID, _ := p.run(t, "long", 0)
	p.stdout.Close()
	p.stderr.Close()
	p.stdin.Close()
	time.Sleep(300 * time.Millisecond)
	if err := p.cmd.Process.Signal(syscall.SIGTERM); err != nil {
		t.Fatal(err)
	}
	p.waitExit(t)
	p.assertStatus(t, runID, store.RunStatusFailed)
}
