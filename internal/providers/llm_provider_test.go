package providers

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"
	"time"
)

const llmTestKey = "sk-test-very-secret"

// llmCall is what the fake API received.
type llmCall struct {
	path   string
	header http.Header
	body   map[string]interface{}
}

// newLLMServer returns a fake API that always gives the same response, and the
// last call it received.
func newLLMServer(t *testing.T, status int, response string) (*httptest.Server, *llmCall) {
	t.Helper()
	t.Setenv("ANTHROPIC_API_KEY", "")
	t.Setenv("OPENAI_API_KEY", "")

	call := &llmCall{}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != "POST" {
			t.Errorf("expected POST, got %s", r.Method)
		}
		call.path = r.URL.Path
		call.header = r.Header
		data, _ := io.ReadAll(r.Body)
		if err := json.Unmarshal(data, &call.body); err != nil {
			t.Errorf("request body is not JSON: %v", err)
		}
		w.WriteHeader(status)
		w.Write([]byte(response))
	}))
	t.Cleanup(server.Close)
	return server, call
}

func llmArgs(api, baseURL string, extra map[string]interface{}) map[string]interface{} {
	args := map[string]interface{}{
		"api":      api,
		"model":    "test-model",
		"prompt":   "Say hi",
		"base-url": baseURL,
		"api-key":  llmTestKey,
	}
	for k, v := range extra {
		args[k] = v
	}
	return args
}

func quoteJSON(s string) string {
	b, _ := json.Marshal(s)
	return string(b)
}

func anthropicResponse(text, stopReason string) string {
	return `{"type":"message","role":"assistant","model":"served-model",
		"content":[{"type":"thinking","thinking":"hmm","signature":"x"},{"type":"text","text":` + quoteJSON(text) + `}],
		"stop_reason":"` + stopReason + `","usage":{"input_tokens":12,"output_tokens":34}}`
}

func openAIResponse(text, finishReason string) string {
	return `{"object":"chat.completion","model":"served-model",
		"choices":[{"index":0,"message":{"role":"assistant","content":` + quoteJSON(text) + `,"refusal":null},"finish_reason":"` + finishReason + `"}],
		"usage":{"prompt_tokens":12,"completion_tokens":34,"total_tokens":46}}`
}

// llmAPIs lists what differs between the two APIs, for tests that cover both.
var llmAPIs = []struct {
	api       string
	response  func(text, stopReason string) string
	stop      string
	cutOff    string
	withheld  string
	envKey    string
	publicURL string
}{
	{"anthropic", anthropicResponse, "end_turn", "max_tokens", "refusal", "ANTHROPIC_API_KEY", "https://api.anthropic.com/v1/messages"},
	{"openai", openAIResponse, "stop", "length", "content_filter", "OPENAI_API_KEY", "https://api.openai.com/v1/chat/completions"},
}

func TestLLMProvider_Registered(t *testing.T) {
	p, err := Get("llm")
	if err != nil {
		t.Fatalf("expected llm provider, got error: %v", err)
	}
	if p.Name() != "llm" {
		t.Errorf("expected name=llm, got %s", p.Name())
	}
}

func TestLLMProvider_Validate(t *testing.T) {
	t.Setenv("ANTHROPIC_API_KEY", "")
	tests := []struct {
		name    string
		extra   map[string]interface{}
		wantErr string
	}{
		{"minimal, without a key", nil, ""},
		{"all params", map[string]interface{}{
			"system": "s", "max-tokens": 10, "temperature": 0.5, "base-url": "http://localhost:11434/v1", "api-key": "k", "json": true}, ""},
		{"integer temperature", map[string]interface{}{"temperature": 0}, ""},
		{"templates", map[string]interface{}{
			"api": "{{input.api}}", "model": "{{input.model}}", "prompt": "{{task.a.output}}", "system": "{{input.s}}",
			"max-tokens": "{{input.max}}", "temperature": "{{input.t}}", "base-url": "{{env.URL}}",
			"api-key": "{{secret.KEY}}", "json": "{{input.json}}"}, ""},
		{"resolved templates are strings", map[string]interface{}{"max-tokens": "100", "temperature": "0.2", "json": "true"}, ""},
		{"optional params resolved to nothing", map[string]interface{}{
			"system": "", "max-tokens": "", "temperature": "", "api-key": "", "json": ""}, ""},
		{"missing api", map[string]interface{}{"api": nil}, "missing required parameter 'api'"},
		{"missing model", map[string]interface{}{"model": ""}, "missing required parameter 'model'"},
		{"missing prompt", map[string]interface{}{"prompt": ""}, "missing required parameter 'prompt'"},
		{"unknown api", map[string]interface{}{"api": "other"}, "invalid api 'other'"},
		{"unknown param", map[string]interface{}{"stream": true}, "unknown parameter 'stream'"},
		{"prompt type", map[string]interface{}{"prompt": 1}, "prompt must be a string"},
		{"zero max-tokens", map[string]interface{}{"max-tokens": 0}, "max-tokens must be a positive integer"},
		{"fractional max-tokens", map[string]interface{}{"max-tokens": 1.5}, "max-tokens must be a positive integer"},
		{"max-tokens text", map[string]interface{}{"max-tokens": "many"}, "max-tokens must be a positive integer"},
		{"temperature text", map[string]interface{}{"temperature": "hot"}, "temperature must be a number"},
		{"temperature NaN", map[string]interface{}{"temperature": "NaN"}, "temperature must be a number"},
		{"json type", map[string]interface{}{"json": "maybe"}, "json must be a boolean"},
		{"base-url without scheme", map[string]interface{}{"base-url": "localhost:11434"}, "invalid base-url"},
		{"base-url resolved to nothing", map[string]interface{}{"base-url": ""}, "invalid base-url"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			args := map[string]interface{}{"api": "anthropic", "model": "m", "prompt": "p"}
			for k, v := range tt.extra {
				args[k] = v
			}
			err := (&LLMProvider{}).Validate(args)
			if tt.wantErr == "" {
				if err != nil {
					t.Errorf("expected valid, got error: %v", err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
				t.Errorf("expected error containing %q, got: %v", tt.wantErr, err)
			}
		})
	}
}

func TestLLMProvider_Run_AnthropicRequest(t *testing.T) {
	server, call := newLLMServer(t, http.StatusOK, anthropicResponse("hi", "end_turn"))

	_, err := (&LLMProvider{}).Run(context.Background(), llmArgs("anthropic", server.URL+"/", map[string]interface{}{"system": "Be brief"}))
	if err != nil {
		t.Fatalf("expected success, got error: %v", err)
	}
	if call.path != "/v1/messages" {
		t.Errorf("expected path /v1/messages, got %s", call.path)
	}
	for name, want := range map[string]string{
		"Authorization":     "Bearer " + llmTestKey,
		"Anthropic-Version": "2026-10-21",
		"Content-Type":      "application/json",
	} {
		if got := call.header.Get(name); got != want {
			t.Errorf("expected header %s=%s, got %s", name, want, got)
		}
	}
	want := map[string]interface{}{
		"model":      "test-model",
		"max_tokens": float64(8192),
		"system":     "Be brief",
		"messages":   []interface{}{map[string]interface{}{"role": "user", "content": "Say hi"}},
	}
	if !reflect.DeepEqual(call.body, want) {
		t.Errorf("expected body %v, got %v", want, call.body)
	}
}

func TestLLMProvider_Run_AnthropicTemperature(t *testing.T) {
	server, call := newLLMServer(t, http.StatusOK, anthropicResponse("hi", "end_turn"))

	_, err := (&LLMProvider{}).Run(context.Background(), llmArgs("anthropic", server.URL, map[string]interface{}{"temperature": 0, "max-tokens": "50"}))
	if err != nil {
		t.Fatalf("expected success, got error: %v", err)
	}
	if got := call.header.Get("anthropic-version"); got != "2023-06-01" {
		t.Errorf("expected the version that accepts temperature, got %s", got)
	}
	if call.body["temperature"] != float64(0) {
		t.Errorf("expected temperature=0 to be sent, got %v", call.body["temperature"])
	}
	if call.body["max_tokens"] != float64(50) {
		t.Errorf("expected max_tokens=50, got %v", call.body["max_tokens"])
	}
}

func TestLLMProvider_Run_OpenAIRequest(t *testing.T) {
	server, call := newLLMServer(t, http.StatusOK, openAIResponse("hi", "stop"))

	_, err := (&LLMProvider{}).Run(context.Background(), llmArgs("openai", server.URL+"/v1", map[string]interface{}{
		"system": "Be brief", "max-tokens": 50, "temperature": 0.5,
	}))
	if err != nil {
		t.Fatalf("expected success, got error: %v", err)
	}
	if call.path != "/v1/chat/completions" {
		t.Errorf("expected path /v1/chat/completions, got %s", call.path)
	}
	if got := call.header.Get("Authorization"); got != "Bearer "+llmTestKey {
		t.Errorf("expected bearer key, got %s", got)
	}
	if got := call.header.Get("anthropic-version"); got != "" {
		t.Errorf("expected no anthropic-version, got %s", got)
	}
	want := map[string]interface{}{
		"model":                 "test-model",
		"max_completion_tokens": float64(50),
		"temperature":           0.5,
		"messages": []interface{}{
			map[string]interface{}{"role": "system", "content": "Be brief"},
			map[string]interface{}{"role": "user", "content": "Say hi"},
		},
	}
	if !reflect.DeepEqual(call.body, want) {
		t.Errorf("expected body %v, got %v", want, call.body)
	}
}

func TestLLMProvider_Run_OpenAIMinimalRequest(t *testing.T) {
	server, call := newLLMServer(t, http.StatusOK, openAIResponse("hi", "stop"))

	_, err := (&LLMProvider{}).Run(context.Background(), llmArgs("openai", server.URL, nil))
	if err != nil {
		t.Fatalf("expected success, got error: %v", err)
	}
	want := map[string]interface{}{
		"model":    "test-model",
		"messages": []interface{}{map[string]interface{}{"role": "user", "content": "Say hi"}},
	}
	if !reflect.DeepEqual(call.body, want) {
		t.Errorf("expected body %v, got %v", want, call.body)
	}
}

func TestLLMProvider_Run_Answers(t *testing.T) {
	jsonMode := map[string]interface{}{"json": true}
	for _, api := range llmAPIs {
		tests := []struct {
			name    string
			text    string
			stop    string
			extra   map[string]interface{}
			want    string
			wantErr string
		}{
			{"text", "Hello there", api.stop, nil, "Hello there", ""},
			{"text keeps its fence", "```\ncode\n```", api.stop, nil, "```\ncode\n```", ""},
			{"cut off text", "Hello th", api.cutOff, nil, "Hello th", ""},
			{"empty", " \n", api.stop, nil, "", "empty answer"},
			{"refused", "Partial", api.withheld, nil, "", "declined to answer"},
			{"json", ` {"a":1} `, api.stop, jsonMode, `{"a":1}`, ""},
			{"json in a fence", "```json\n{\"a\":\"```\"}\n```\n", api.stop, jsonMode, "{\"a\":\"```\"}", ""},
			{"json in a plain fence", "```\n[1]\n```", api.stop, jsonMode, `[1]`, ""},
			{"bad json", "Sure! private-answer", api.stop, jsonMode, "", "not valid JSON"},
			{"bad json in a fence", "```json\n{private-answer\n```", api.stop, jsonMode, "", "not valid JSON"},
			{"cut off json", `{"a":1}`, api.cutOff, jsonMode, "", "cut off by the token limit"},
		}
		for _, tt := range tests {
			t.Run(api.api+"/"+tt.name, func(t *testing.T) {
				server, _ := newLLMServer(t, http.StatusOK, api.response(tt.text, tt.stop))
				result, err := (&LLMProvider{}).Run(context.Background(), llmArgs(api.api, server.URL, tt.extra))
				if tt.wantErr != "" {
					if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
						t.Fatalf("expected error containing %q, got: %v", tt.wantErr, err)
					}
					if strings.Contains(err.Error(), "private-answer") {
						t.Errorf("expected the answer to stay out of the error, got: %v", err)
					}
					return
				}
				if err != nil {
					t.Fatalf("expected success, got error: %v", err)
				}
				if result.Output != tt.want {
					t.Errorf("expected output %q, got %q", tt.want, result.Output)
				}
				wantMeta := map[string]string{
					"model": "served-model", "input_tokens": "12", "output_tokens": "34", "stop_reason": tt.stop,
				}
				if !reflect.DeepEqual(result.Metadata, wantMeta) {
					t.Errorf("expected metadata %v, got %v", wantMeta, result.Metadata)
				}
			})
		}
	}
}

func TestLLMProvider_Run_OpenAIRefusal(t *testing.T) {
	server, _ := newLLMServer(t, http.StatusOK,
		`{"choices":[{"message":{"role":"assistant","content":null,"refusal":"I can't"},"finish_reason":"stop"}]}`)
	_, err := (&LLMProvider{}).Run(context.Background(), llmArgs("openai", server.URL, nil))
	if err == nil || !strings.Contains(err.Error(), "declined to answer") {
		t.Errorf("expected refusal error, got: %v", err)
	}
}

func TestLLMProvider_Run_JSONInstruction(t *testing.T) {
	extra := map[string]interface{}{"json": true, "system": "Be brief"}

	server, call := newLLMServer(t, http.StatusOK, anthropicResponse("{}", "end_turn"))
	if _, err := (&LLMProvider{}).Run(context.Background(), llmArgs("anthropic", server.URL, extra)); err != nil {
		t.Fatalf("expected success, got error: %v", err)
	}
	if want := "Be brief\n\n" + llmJSONInstruction; call.body["system"] != want {
		t.Errorf("expected system %q, got %q", want, call.body["system"])
	}

	server, call = newLLMServer(t, http.StatusOK, openAIResponse("{}", "stop"))
	if _, err := (&LLMProvider{}).Run(context.Background(), llmArgs("openai", server.URL, map[string]interface{}{"json": true})); err != nil {
		t.Fatalf("expected success, got error: %v", err)
	}
	want := map[string]interface{}{"role": "system", "content": llmJSONInstruction}
	if got := call.body["messages"].([]interface{})[0]; !reflect.DeepEqual(got, want) {
		t.Errorf("expected first message %v, got %v", want, got)
	}
}

func TestLLMProvider_Run_APIError(t *testing.T) {
	for _, api := range llmAPIs {
		t.Run(api.api, func(t *testing.T) {
			server, _ := newLLMServer(t, http.StatusUnauthorized,
				`{"type":"error","error":{"type":"authentication_error","message":"invalid key `+llmTestKey+`"}}`)
			_, err := (&LLMProvider{}).Run(context.Background(), llmArgs(api.api, server.URL, nil))
			if err == nil || !strings.Contains(err.Error(), "status 401: invalid key ***") {
				t.Fatalf("expected status and provider message, got: %v", err)
			}
			if strings.Contains(err.Error(), llmTestKey) {
				t.Errorf("expected the key to stay out of the error, got: %v", err)
			}
		})
	}
}

func TestLLMProvider_Run_ErrorWithoutMessage(t *testing.T) {
	server, _ := newLLMServer(t, http.StatusBadGateway, "<html>bad gateway</html>")
	_, err := (&LLMProvider{}).Run(context.Background(), llmArgs("openai", server.URL, nil))
	if err == nil || !strings.Contains(err.Error(), "status 502") || strings.Contains(err.Error(), "<html>") {
		t.Errorf("expected 502 error without the page, got: %v", err)
	}
}

func TestLLMProvider_Run_ConnectionErrorHidesKey(t *testing.T) {
	server, _ := newLLMServer(t, http.StatusOK, "")
	server.Close()
	_, err := (&LLMProvider{}).Run(context.Background(), llmArgs("openai", server.URL, nil))
	if err == nil || strings.Contains(err.Error(), llmTestKey) {
		t.Errorf("expected connection error without the key, got: %v", err)
	}
}

func TestLLMProvider_Run_InvalidResponse(t *testing.T) {
	for _, body := range []string{"not json", `{"choices":[]}`} {
		server, _ := newLLMServer(t, http.StatusOK, body)
		_, err := (&LLMProvider{}).Run(context.Background(), llmArgs("openai", server.URL, nil))
		if err == nil || !strings.Contains(err.Error(), "failed to parse openai response") {
			t.Errorf("expected parse error for %q, got: %v", body, err)
		}
	}
}

func TestLLMProvider_Run_ResponseTooLarge(t *testing.T) {
	server, _ := newLLMServer(t, http.StatusOK, openAIResponse(strings.Repeat("a", maxLLMResponseSize), "stop"))
	_, err := (&LLMProvider{}).Run(context.Background(), llmArgs("openai", server.URL, nil))
	if err == nil || !strings.Contains(err.Error(), "response exceeds") {
		t.Errorf("expected size error, got: %v", err)
	}
}

func TestLLMProvider_Run_Key(t *testing.T) {
	for _, api := range llmAPIs {
		t.Run(api.api, func(t *testing.T) {
			server, call := newLLMServer(t, http.StatusOK, api.response("hi", api.stop))
			args := llmArgs(api.api, server.URL, map[string]interface{}{"api-key": ""})

			// A custom base-url works without a key.
			if _, err := (&LLMProvider{}).Run(context.Background(), args); err != nil {
				t.Fatalf("expected success without a key, got error: %v", err)
			}
			if _, ok := call.header["Authorization"]; ok {
				t.Errorf("expected no Authorization header, got %s", call.header.Get("Authorization"))
			}

			// The public endpoint does not, and fails before any request.
			delete(args, "base-url")
			_, err := (&LLMProvider{}).Run(context.Background(), args)
			if err == nil || !strings.Contains(err.Error(), "missing API key") || !strings.Contains(err.Error(), api.envKey) {
				t.Errorf("expected missing key error naming %s, got: %v", api.envKey, err)
			}

			t.Setenv(api.envKey, "from-env")
			req, err := newLLMRequest(args)
			if err != nil {
				t.Fatalf("expected the key from the environment to be used, got error: %v", err)
			}
			if req.apiKey != "from-env" || req.endpoint != api.publicURL {
				t.Errorf("expected key from-env and endpoint %s, got %s and %s", api.publicURL, req.apiKey, req.endpoint)
			}
		})
	}
}

func TestLLMProvider_Run_Cancelled(t *testing.T) {
	for _, api := range llmAPIs {
		t.Run(api.api, func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			release := make(chan struct{})
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				cancel()
				<-release
			}))
			defer server.Close()
			defer close(release)

			done := make(chan error, 1)
			go func() {
				_, err := (&LLMProvider{}).Run(ctx, llmArgs(api.api, server.URL, nil))
				done <- err
			}()
			select {
			case err := <-done:
				if !errors.Is(err, context.Canceled) {
					t.Errorf("expected context.Canceled, got: %v", err)
				}
			case <-time.After(5 * time.Second):
				t.Fatal("Run did not return after cancellation")
			}
		})
	}
}
