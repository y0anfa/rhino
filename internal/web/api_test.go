package web

import (
	"context"
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/y0anfa/rhino/internal/config"
	"github.com/y0anfa/rhino/internal/logger"
	"github.com/y0anfa/rhino/internal/store"
	"go.uber.org/zap"
	"go.uber.org/zap/zaptest/observer"
)

const sampleWorkflow = `name: api-sample
description: sample
settings:
  max-tries: 1
  timeout: 5s
trigger:
  name: t1
  type: manual
tasks:
  - name: hello
    provider: shell
    params:
      command: echo
      args: ["hi"]
order:
  - [hello]
`

// baseURL is where the tests address the dashboard, which checks the Host header.
const baseURL = "http://127.0.0.1:9090"

func setup(t *testing.T) http.Handler {
	t.Helper()
	dir := t.TempDir()
	wfDir := filepath.Join(dir, "workflows")
	if err := os.MkdirAll(wfDir, 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(wfDir, "api-sample.yaml"), []byte(sampleWorkflow), 0644); err != nil {
		t.Fatal(err)
	}
	cfgPath := filepath.Join(dir, "config.yaml")
	if err := os.WriteFile(cfgPath, []byte("workflows-dir: "+wfDir+"\nport: 8888\n"), 0644); err != nil {
		t.Fatal(err)
	}
	t.Setenv(config.EnvConfigPath, cfgPath)
	config.Reset()
	t.Cleanup(config.Reset)

	if err := store.Init(filepath.Join(dir, "history.db")); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(store.CloseGlobal)

	return NewServer("127.0.0.1", 0).Handler()
}

func do(t *testing.T, h http.Handler, method, path string) (*httptest.ResponseRecorder, map[string]interface{}) {
	t.Helper()
	req := httptest.NewRequest(method, baseURL+path, nil)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	var body map[string]interface{}
	if rec.Body.Len() > 0 && rec.Header().Get("Content-Type") == "application/json" {
		_ = json.Unmarshal(rec.Body.Bytes(), &body)
	}
	return rec, body
}

func TestAPI_WorkflowDetail(t *testing.T) {
	h := setup(t)

	rec, body := do(t, h, http.MethodGet, "/api/workflows/api-sample")
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", rec.Code, rec.Body.String())
	}
	if body["name"] != "api-sample" {
		t.Errorf("unexpected body: %v", body)
	}
	tasks, _ := body["tasks"].([]interface{})
	if len(tasks) != 1 {
		t.Errorf("expected one task in summary, got %v", body["tasks"])
	}

	rec, _ = do(t, h, http.MethodGet, "/api/workflows/nope")
	if rec.Code != http.StatusNotFound {
		t.Errorf("expected 404 for unknown workflow, got %d", rec.Code)
	}
}

func TestAPI_TriggerRun_Wait(t *testing.T) {
	h := setup(t)

	rec, body := do(t, h, http.MethodPost, "/api/workflows/api-sample/run?wait=true")
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", rec.Code, rec.Body.String())
	}
	if body["status"] != "success" {
		t.Fatalf("expected success, got %v", body)
	}
	runID, _ := body["run_id"].(string)

	rec, detail := do(t, h, http.MethodGet, "/api/runs/"+runID)
	if rec.Code != http.StatusOK {
		t.Fatalf("expected run detail, got %d: %s", rec.Code, rec.Body.String())
	}
	tasks, _ := detail["tasks"].([]interface{})
	if len(tasks) != 1 {
		t.Fatalf("expected the run to have one recorded task, got %v", detail["tasks"])
	}
}

func TestAPI_TriggerRun_Async(t *testing.T) {
	h := setup(t)

	rec, body := do(t, h, http.MethodPost, "/api/workflows/api-sample/run")
	if rec.Code != http.StatusAccepted {
		t.Fatalf("expected 202, got %d: %s", rec.Code, rec.Body.String())
	}
	runID, _ := body["run_id"].(string)
	if runID == "" {
		t.Fatalf("expected a run_id, got %v", body)
	}

	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if run, err := store.Global().GetRun(runID); err == nil && run.Status == store.RunStatusSuccess {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatal("async run never completed under the returned run_id")
}

func TestAPI_TriggerRun_RequiresPost(t *testing.T) {
	h := setup(t)
	rec, _ := do(t, h, http.MethodGet, "/api/workflows/api-sample/run")
	if rec.Code != http.StatusMethodNotAllowed {
		t.Errorf("expected 405, got %d", rec.Code)
	}
}

func TestAPI_Runs_Filters(t *testing.T) {
	h := setup(t)
	do(t, h, http.MethodPost, "/api/workflows/api-sample/run?wait=true")

	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, baseURL+"/api/runs?since=1h&limit=5", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", rec.Code, rec.Body.String())
	}
	var runs []map[string]interface{}
	if err := json.Unmarshal(rec.Body.Bytes(), &runs); err != nil {
		t.Fatalf("expected a JSON array, got %s", rec.Body.String())
	}
	if len(runs) != 1 {
		t.Errorf("expected one run, got %d", len(runs))
	}

	rec, _ = do(t, h, http.MethodGet, "/api/runs?since=yesterday")
	if rec.Code != http.StatusBadRequest {
		t.Errorf("expected 400 for a bad since value, got %d", rec.Code)
	}

	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, baseURL+"/api/runs?workflow=none", nil))
	if rec.Body.String() != "[]\n" {
		t.Errorf("expected an empty JSON array, got %q", rec.Body.String())
	}
}

const inputWorkflow = `name: api-inputs
settings:
  max-tries: 1
  timeout: 5s
trigger:
  name: t1
  type: manual
inputs:
  env:
    default: staging
  version:
    required: true
tasks:
  - name: say
    provider: shell
    params:
      command: echo
      args: ["{{input.env}}/{{input.version}}"]
order:
  - [say]
`

func TestAPI_TriggerRun_Inputs(t *testing.T) {
	h := setup(t)
	if err := os.WriteFile(filepath.Join(config.GetString("workflows-dir"), "api-inputs.yaml"), []byte(inputWorkflow), 0644); err != nil {
		t.Fatal(err)
	}

	rec, body := do(t, h, http.MethodGet, "/api/workflows/api-inputs")
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d", rec.Code)
	}
	if inputs, _ := body["inputs"].(map[string]interface{}); inputs["version"] == nil {
		t.Errorf("expected declared inputs in the summary, got %v", body["inputs"])
	}

	rec, body = do(t, h, http.MethodPost, "/api/workflows/api-inputs/run?wait=true")
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for a missing required input, got %d: %v", rec.Code, body)
	}

	rec, body = do(t, h, http.MethodPost, "/api/workflows/api-inputs/run?wait=true&version=1&typo=x")
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for an undeclared input, got %d: %v", rec.Code, body)
	}

	req := httptest.NewRequest(http.MethodPost, baseURL+"/api/workflows/api-inputs/run?wait=true", strings.NewReader(`{"version": 42, "env": "prod"}`))
	req.Header.Set("Content-Type", "application/json")
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", rec.Code, rec.Body.String())
	}
	var resp map[string]interface{}
	_ = json.Unmarshal(rec.Body.Bytes(), &resp)
	runID, _ := resp["run_id"].(string)

	rec, detail := do(t, h, http.MethodGet, "/api/runs/"+runID)
	if rec.Code != http.StatusOK {
		t.Fatal(rec.Body.String())
	}
	run, _ := detail["run"].(map[string]interface{})
	inputs, _ := run["inputs"].(map[string]interface{})
	if inputs["version"] != "42" || inputs["env"] != "prod" {
		t.Errorf("expected inputs on the recorded run, got %v", run["inputs"])
	}
	tasks, _ := detail["tasks"].([]interface{})
	if len(tasks) != 1 || !strings.Contains(tasks[0].(map[string]interface{})["output"].(string), "prod/42") {
		t.Errorf("task did not see the inputs: %v", tasks)
	}
}

func TestAPI_CrossOrigin(t *testing.T) {
	h := setup(t)

	tests := []struct {
		name    string
		method  string
		path    string
		headers map[string]string
		want    int
	}{
		{"no browser headers", http.MethodPost, "/api/workflows/api-sample/run?wait=true", nil, http.StatusOK},
		{"dashboard page", http.MethodPost, "/api/workflows/api-sample/run?wait=true",
			map[string]string{"Sec-Fetch-Site": "same-origin", "Origin": baseURL}, http.StatusOK},
		{"dashboard page in an old browser", http.MethodPost, "/api/workflows/api-sample/run?wait=true",
			map[string]string{"Origin": baseURL}, http.StatusOK},
		{"other site", http.MethodPost, "/api/workflows/api-sample/run?wait=true",
			map[string]string{"Sec-Fetch-Site": "cross-site", "Origin": "https://evil.example"}, http.StatusForbidden},
		{"other port on the same machine", http.MethodPost, "/api/workflows/api-sample/run?wait=true",
			map[string]string{"Sec-Fetch-Site": "same-site", "Origin": "http://127.0.0.1:3000"}, http.StatusForbidden},
		{"other site in an old browser", http.MethodPost, "/api/workflows/api-sample/run?wait=true",
			map[string]string{"Origin": "https://evil.example"}, http.StatusForbidden},
		{"read from a link on another site", http.MethodGet, "/",
			map[string]string{"Sec-Fetch-Site": "cross-site"}, http.StatusOK},
	}
	wantRuns := 0
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			req := httptest.NewRequest(tt.method, baseURL+tt.path, nil)
			for k, v := range tt.headers {
				req.Header.Set(k, v)
			}
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, req)
			if rec.Code != tt.want {
				t.Errorf("expected %d, got %d: %s", tt.want, rec.Code, rec.Body.String())
			}
		})
		if tt.method == http.MethodPost && tt.want == http.StatusOK {
			wantRuns++
		}
	}

	runs, err := store.Global().ListRuns(store.RunFilter{Limit: 100})
	if err != nil {
		t.Fatal(err)
	}
	if len(runs) != wantRuns {
		t.Errorf("expected %d runs, got %d: a rejected request started one", wantRuns, len(runs))
	}
}

func TestAPI_HostHeader(t *testing.T) {
	setup(t)

	tests := []struct {
		listen string
		host   string
		want   int
	}{
		{"127.0.0.1", "127.0.0.1:9090", http.StatusOK},
		{"127.0.0.1", "127.0.0.1", http.StatusOK},
		{"127.0.0.1", "localhost:9090", http.StatusOK},
		{"127.0.0.1", "LOCALHOST", http.StatusOK},
		{"127.0.0.1", "[::1]:9090", http.StatusOK},
		{"127.0.0.1", "[::1]", http.StatusOK},
		{"127.0.0.1", "evil.example:9090", http.StatusForbidden},
		{"127.0.0.1", "localhost.evil.example", http.StatusForbidden},
		{"127.0.0.1", "127.0.0.1.evil.example", http.StatusForbidden},
		{"127.0.0.1", "192.168.1.10:9090", http.StatusForbidden},
		{"127.0.0.1", "", http.StatusForbidden},
		{"localhost", "evil.example", http.StatusForbidden},
		{"::1", "evil.example", http.StatusForbidden},
		{"0.0.0.0", "rhino.example:9090", http.StatusOK},
		{"192.168.1.10", "rhino.example", http.StatusOK},
	}
	for _, tt := range tests {
		t.Run(tt.listen+" "+tt.host, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodGet, "/api/health", nil)
			req.Host = tt.host
			rec := httptest.NewRecorder()
			NewServer(tt.listen, 0).Handler().ServeHTTP(rec, req)
			if rec.Code != tt.want {
				t.Errorf("expected %d, got %d: %s", tt.want, rec.Code, rec.Body.String())
			}
		})
	}
}

func TestAPI_WorkflowName_StaysInWorkflowsDir(t *testing.T) {
	h := setup(t)
	wfDir := config.GetString("workflows-dir")
	outside := strings.Replace(sampleWorkflow, "api-sample", "outside", 1)
	// The second file is what a backslash name resolves to outside Windows,
	// where only the explicit check rejects it.
	for _, path := range []string{filepath.Join(wfDir, "..", "outside.yaml"), filepath.Join(wfDir, `..\outside.yaml`)} {
		if err := os.WriteFile(path, []byte(outside), 0644); err != nil {
			t.Fatal(err)
		}
	}

	for name, want := range map[string]int{
		"..%2Foutside":              http.StatusNotFound,
		"..%2foutside":              http.StatusNotFound,
		"api-sample%2F..%2Foutside": http.StatusNotFound,
		"%2E%2E%2Foutside":          http.StatusNotFound,
		"..%5Coutside":              http.StatusBadRequest,
	} {
		rec, _ := do(t, h, http.MethodGet, "/api/workflows/"+name)
		if rec.Code != want {
			t.Errorf("GET %s: expected %d, got %d: %s", name, want, rec.Code, rec.Body.String())
		}
		rec, _ = do(t, h, http.MethodPost, "/api/workflows/"+name+"/run?wait=true")
		if rec.Code != want {
			t.Errorf("POST %s: expected %d, got %d: %s", name, want, rec.Code, rec.Body.String())
		}
	}
}

func TestServer_Start_ReportsBindFailure(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()

	srv := NewServer("127.0.0.1", ln.Addr().(*net.TCPAddr).Port)
	if err := srv.Start(); err == nil {
		srv.Stop(context.Background())
		t.Fatal("expected an error for a port already in use")
	}
}

func TestServer_Start_WarnsWhenNotLoopback(t *testing.T) {
	for host, want := range map[string]int{"127.0.0.1": 0, "localhost": 0, "0.0.0.0": 1} {
		core, logs := observer.New(zap.WarnLevel)
		previous := logger.Logger
		logger.Logger = zap.New(core)
		srv := NewServer(host, 0)
		err := srv.Start()
		logger.Logger = previous
		if err != nil {
			t.Fatalf("%s: %v", host, err)
		}
		srv.Stop(context.Background())
		if logs.Len() != want {
			t.Errorf("%s: expected %d warnings, got %v", host, want, logs.All())
		}
	}
}
