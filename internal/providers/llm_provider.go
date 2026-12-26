package providers

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"strconv"
	"strings"

	"github.com/y0anfa/rhino/internal/logger"
	"go.uber.org/zap"
)

const (
	llmAPIAnthropic = "anthropic"
	llmAPIOpenAI    = "openai"

	// Each base URL follows its vendor's own convention: the OpenAI one
	// includes the /v1 prefix, the Anthropic one does not.
	anthropicBaseURL = "https://api.anthropic.com"
	anthropicPath    = "v1/messages"
	openAIBaseURL    = "https://api.openai.com/v1"
	openAIPath       = "chat/completions"

	anthropicVersion = "2026-10-21"
	// anthropicVersion rejects temperature for every model. The previous
	// version still accepts it, for the models that support it.
	anthropicTemperatureVersion = "2023-06-01"

	// defaultAnthropicMaxTokens is used when max-tokens is not set, because the
	// Messages API requires a limit. Thinking tokens count toward it.
	defaultAnthropicMaxTokens = 8192

	maxLLMResponseSize = 10 << 20 // 10MB
	// maxLLMErrorMessage caps how much of the API's error message is attached
	// to the returned error.
	maxLLMErrorMessage = 1024

	llmJSONInstruction = "Respond with a single valid JSON value and nothing else: no explanation and no markdown code fence."
)

// llmCodeFence matches an answer that is wrapped as a whole in a code fence.
var llmCodeFence = regexp.MustCompile("(?is)^```(?:json)?\\s*(.*?)\\s*```$")

// LLMProvider sends a single prompt to a language model.
type LLMProvider struct{}

func (p *LLMProvider) Name() string { return "llm" }

// Validate runs on raw params as well as on resolved ones, so values that still
// hold a template are only checked for their type.
func (p *LLMProvider) Validate(args map[string]interface{}) error {
	requiredParams := []string{"api", "model", "prompt"}
	for _, param := range requiredParams {
		if args[param] == nil || args[param] == "" {
			return fmt.Errorf("llm provider validation failed: missing required parameter '%s'", param)
		}
	}

	for key, value := range args {
		switch key {
		case "api", "model", "prompt", "system", "base-url", "api-key":
			if value == nil {
				continue
			}
			if _, ok := value.(string); !ok {
				return fmt.Errorf("llm provider validation failed: %s must be a string, got %T", key, value)
			}
		case "max-tokens", "temperature", "json":
		default:
			return fmt.Errorf("llm provider validation failed: unknown parameter '%s'", key)
		}

		if s, ok := value.(string); ok && strings.Contains(s, "{{") {
			continue
		}

		var err error
		switch key {
		case "api":
			if value != llmAPIAnthropic && value != llmAPIOpenAI {
				err = fmt.Errorf("invalid api '%s': expected %s or %s", value, llmAPIAnthropic, llmAPIOpenAI)
			}
		case "base-url":
			_, err = parseLLMBaseURL(value.(string))
		case "max-tokens":
			_, err = parseLLMMaxTokens(value)
		case "temperature":
			_, err = parseLLMTemperature(value)
		case "json":
			_, err = parseLLMJSON(value)
		}
		if err != nil {
			return fmt.Errorf("llm provider validation failed: %w", err)
		}
	}
	return nil
}

func (p *LLMProvider) Run(ctx context.Context, args map[string]interface{}) (*TaskResult, error) {
	llmReq, err := newLLMRequest(args)
	if err != nil {
		return nil, fmt.Errorf("llm provider: %w", err)
	}

	req, err := llmReq.httpRequest(ctx)
	if err != nil {
		return nil, fmt.Errorf("llm provider failed to create request: %w", err)
	}

	client := &http.Client{}
	resp, err := client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("llm provider request failed: %w", err)
	}
	defer resp.Body.Close()

	respBody, err := io.ReadAll(io.LimitReader(resp.Body, maxLLMResponseSize+1))
	if err != nil {
		return nil, fmt.Errorf("llm provider failed to read response body: %w", err)
	}

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, fmt.Errorf("llm provider request failed with status %d: %s",
			resp.StatusCode, llmErrorMessage(respBody, llmReq.apiKey))
	}
	if len(respBody) > maxLLMResponseSize {
		return nil, fmt.Errorf("llm provider: response exceeds %d bytes", maxLLMResponseSize)
	}

	answer, err := llmReq.parseResponse(respBody)
	if err != nil {
		return nil, fmt.Errorf("llm provider: %w", err)
	}

	logger.Info("llm request completed",
		zap.String("api", llmReq.api),
		zap.String("model", answer.model),
		zap.Int("input_tokens", answer.inputTokens),
		zap.Int("output_tokens", answer.outputTokens),
		zap.String("stop_reason", answer.stopReason))

	// The answer itself stays out of these errors: they are logged.
	if answer.refused {
		return nil, fmt.Errorf("llm provider: the model declined to answer (stop reason '%s')", answer.stopReason)
	}
	if strings.TrimSpace(answer.text) == "" {
		return nil, fmt.Errorf("llm provider: the model returned an empty answer (stop reason '%s')", answer.stopReason)
	}

	output := answer.text
	if llmReq.json {
		if answer.truncated {
			return nil, fmt.Errorf("llm provider: the JSON answer was cut off by the token limit (stop reason '%s', %d output tokens)",
				answer.stopReason, answer.outputTokens)
		}
		output = stripCodeFence(output)
		if !json.Valid([]byte(output)) {
			return nil, fmt.Errorf("llm provider: the answer is not valid JSON")
		}
	}

	return &TaskResult{
		Output: output,
		Metadata: map[string]string{
			"model":         answer.model,
			"input_tokens":  strconv.Itoa(answer.inputTokens),
			"output_tokens": strconv.Itoa(answer.outputTokens),
			"stop_reason":   answer.stopReason,
		},
	}, nil
}

// llmRequest holds the resolved and parsed task params.
type llmRequest struct {
	api         string
	endpoint    string
	apiKey      string
	model       string
	system      string
	prompt      string
	maxTokens   int      // 0 when not set
	temperature *float64 // nil when not set
	json        bool
}

func newLLMRequest(args map[string]interface{}) (*llmRequest, error) {
	r := &llmRequest{}
	r.api, _ = args["api"].(string)
	r.model, _ = args["model"].(string)
	r.system, _ = args["system"].(string)
	r.prompt, _ = args["prompt"].(string)
	r.apiKey, _ = args["api-key"].(string)

	var baseURL, path, keyEnv string
	switch r.api {
	case llmAPIAnthropic:
		baseURL, path, keyEnv = anthropicBaseURL, anthropicPath, "ANTHROPIC_API_KEY"
	case llmAPIOpenAI:
		baseURL, path, keyEnv = openAIBaseURL, openAIPath, "OPENAI_API_KEY"
	default:
		return nil, fmt.Errorf("invalid api '%s': expected %s or %s", r.api, llmAPIAnthropic, llmAPIOpenAI)
	}

	customURL, isCustom := args["base-url"].(string)
	if isCustom {
		baseURL = customURL
	}
	u, err := parseLLMBaseURL(baseURL)
	if err != nil {
		return nil, err
	}
	r.endpoint = u.JoinPath(path).String()

	if r.apiKey == "" {
		r.apiKey = os.Getenv(keyEnv)
	}
	// Local models usually need no key.
	if r.apiKey == "" && !isCustom {
		return nil, fmt.Errorf("missing API key for %s: set the 'api-key' parameter or %s", r.api, keyEnv)
	}

	if r.maxTokens, err = parseLLMMaxTokens(args["max-tokens"]); err != nil {
		return nil, err
	}
	if r.temperature, err = parseLLMTemperature(args["temperature"]); err != nil {
		return nil, err
	}
	if r.json, err = parseLLMJSON(args["json"]); err != nil {
		return nil, err
	}
	if r.json {
		r.system = strings.TrimSpace(r.system + "\n\n" + llmJSONInstruction)
	}
	return r, nil
}

func (r *llmRequest) httpRequest(ctx context.Context) (*http.Request, error) {
	messages := []map[string]string{{"role": "user", "content": r.prompt}}
	payload := map[string]interface{}{"model": r.model}

	switch r.api {
	case llmAPIAnthropic:
		payload["max_tokens"] = defaultAnthropicMaxTokens
		if r.maxTokens > 0 {
			payload["max_tokens"] = r.maxTokens
		}
		if r.system != "" {
			payload["system"] = r.system
		}
	case llmAPIOpenAI:
		// max_tokens is deprecated, and reasoning models reject it.
		if r.maxTokens > 0 {
			payload["max_completion_tokens"] = r.maxTokens
		}
		if r.system != "" {
			messages = append([]map[string]string{{"role": "system", "content": r.system}}, messages...)
		}
	}
	payload["messages"] = messages
	if r.temperature != nil {
		payload["temperature"] = *r.temperature
	}

	body, err := json.Marshal(payload)
	if err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, r.endpoint, bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	if r.apiKey != "" {
		req.Header.Set("Authorization", "Bearer "+r.apiKey)
	}
	if r.api == llmAPIAnthropic {
		version := anthropicVersion
		if r.temperature != nil {
			version = anthropicTemperatureVersion
		}
		req.Header.Set("anthropic-version", version)
	}
	return req, nil
}

// llmAnswer is a response of either API.
type llmAnswer struct {
	text         string
	model        string
	inputTokens  int
	outputTokens int
	stopReason   string
	truncated    bool
	refused      bool
}

func (r *llmRequest) parseResponse(body []byte) (*llmAnswer, error) {
	var answer *llmAnswer
	var err error
	if r.api == llmAPIAnthropic {
		answer, err = parseAnthropicResponse(body)
	} else {
		answer, err = parseOpenAIResponse(body)
	}
	if err != nil {
		return nil, fmt.Errorf("failed to parse %s response: %w", r.api, err)
	}
	if answer.model == "" {
		answer.model = r.model
	}
	return answer, nil
}

func parseAnthropicResponse(body []byte) (*llmAnswer, error) {
	var resp struct {
		Model   string `json:"model"`
		Content []struct {
			Type string `json:"type"`
			Text string `json:"text"`
		} `json:"content"`
		StopReason string `json:"stop_reason"`
		Usage      struct {
			InputTokens  int `json:"input_tokens"`
			OutputTokens int `json:"output_tokens"`
		} `json:"usage"`
	}
	if err := json.Unmarshal(body, &resp); err != nil {
		return nil, err
	}

	// Thinking blocks can precede the text.
	var text strings.Builder
	for _, block := range resp.Content {
		if block.Type == "text" {
			text.WriteString(block.Text)
		}
	}
	return &llmAnswer{
		text:         text.String(),
		model:        resp.Model,
		inputTokens:  resp.Usage.InputTokens,
		outputTokens: resp.Usage.OutputTokens,
		stopReason:   resp.StopReason,
		truncated:    resp.StopReason == "max_tokens" || resp.StopReason == "model_context_window_exceeded",
		refused:      resp.StopReason == "refusal",
	}, nil
}

func parseOpenAIResponse(body []byte) (*llmAnswer, error) {
	var resp struct {
		Model   string `json:"model"`
		Choices []struct {
			FinishReason string `json:"finish_reason"`
			Message      struct {
				Content string `json:"content"`
				Refusal string `json:"refusal"`
			} `json:"message"`
		} `json:"choices"`
		Usage struct {
			PromptTokens     int `json:"prompt_tokens"`
			CompletionTokens int `json:"completion_tokens"`
		} `json:"usage"`
	}
	if err := json.Unmarshal(body, &resp); err != nil {
		return nil, err
	}
	if len(resp.Choices) == 0 {
		return nil, fmt.Errorf("no choices in response")
	}

	choice := resp.Choices[0]
	return &llmAnswer{
		text:         choice.Message.Content,
		model:        resp.Model,
		inputTokens:  resp.Usage.PromptTokens,
		outputTokens: resp.Usage.CompletionTokens,
		stopReason:   choice.FinishReason,
		truncated:    choice.FinishReason == "length",
		refused:      choice.Message.Refusal != "" || choice.FinishReason == "content_filter",
	}, nil
}

// llmErrorMessage extracts the message of an API error; both APIs send it as
// error.message. Servers may echo the key they rejected, so it is masked.
func llmErrorMessage(body []byte, apiKey string) string {
	var resp struct {
		Error struct {
			Message string `json:"message"`
		} `json:"error"`
	}
	if err := json.Unmarshal(body, &resp); err != nil || resp.Error.Message == "" {
		return "no error message in the response"
	}

	msg := resp.Error.Message
	if apiKey != "" {
		msg = strings.ReplaceAll(msg, apiKey, "***")
	}
	if len(msg) > maxLLMErrorMessage {
		msg = strings.ToValidUTF8(msg[:maxLLMErrorMessage], "") + "..."
	}
	return msg
}

// stripCodeFence removes a markdown code fence that surrounds the whole answer.
func stripCodeFence(s string) string {
	s = strings.TrimSpace(s)
	if m := llmCodeFence.FindStringSubmatch(s); m != nil {
		return m[1]
	}
	return s
}

// parseLLMBaseURL rejects an empty value instead of falling back to the public
// address: a prompt meant for a local model must not leave the machine because
// a template resolved to nothing.
func parseLLMBaseURL(s string) (*url.URL, error) {
	u, err := url.Parse(s)
	if err != nil {
		return nil, fmt.Errorf("invalid base-url: %w", err)
	}
	if (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return nil, fmt.Errorf("invalid base-url '%s': expected an http or https URL", s)
	}
	return u, nil
}

// The parsers below also accept strings, because a param set from a template
// always resolves to one. Nil and empty values mean the param is not set.

func parseLLMMaxTokens(value interface{}) (int, error) {
	if value == nil || value == "" {
		return 0, nil
	}
	n := 0
	switch v := value.(type) {
	case int:
		n = v
	case string:
		n, _ = strconv.Atoi(strings.TrimSpace(v))
	}
	if n <= 0 {
		return 0, fmt.Errorf("max-tokens must be a positive integer, got '%v'", value)
	}
	return n, nil
}

func parseLLMTemperature(value interface{}) (*float64, error) {
	if value == nil || value == "" {
		return nil, nil
	}
	t := math.NaN()
	switch v := value.(type) {
	case int:
		t = float64(v)
	case float64:
		t = v
	case string:
		if parsed, err := strconv.ParseFloat(strings.TrimSpace(v), 64); err == nil {
			t = parsed
		}
	}
	// JSON cannot carry NaN or infinity.
	if math.IsNaN(t) || math.IsInf(t, 0) {
		return nil, fmt.Errorf("temperature must be a number, got '%v'", value)
	}
	return &t, nil
}

func parseLLMJSON(value interface{}) (bool, error) {
	if value == nil || value == "" {
		return false, nil
	}
	switch v := value.(type) {
	case bool:
		return v, nil
	case string:
		if b, err := strconv.ParseBool(strings.TrimSpace(v)); err == nil {
			return b, nil
		}
	}
	return false, fmt.Errorf("json must be a boolean, got '%v'", value)
}

func init() {
	Register(&LLMProvider{})
}
