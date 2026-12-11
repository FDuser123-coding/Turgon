package legacy

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"
)

// OpenAI is a Model on any server that speaks the OpenAI chat completions
// API with structured outputs (response_format json_schema): OpenAI, Azure
// OpenAI, Mistral, and models run in your own network with vLLM or Ollama.
type OpenAI struct {
	// BaseURL is where /chat/completions is, such as
	// https://api.openai.com/v1, http://ollama:11434/v1 or, on Azure,
	// https://<resource>.openai.azure.com/openai/v1.
	BaseURL string
	Model   string
	// APIKey is sent as a bearer token, or in KeyHeader when it is set
	// (api-key on Azure). Local servers may need none.
	APIKey    string
	KeyHeader string
	// Query is added to every request's URL (api-version on Azure's older
	// deployment URLs).
	Query url.Values
	// MaxTokens caps the answer (max_completion_tokens); 0 leaves the
	// server's default.
	MaxTokens int
	Client    *http.Client
}

func (o *OpenAI) Answer(ctx context.Context, req Request, out any) error {
	payload := map[string]any{
		"model": o.Model,
		"messages": []map[string]string{
			{"role": "system", "content": req.System},
			{"role": "user", "content": req.Prompt},
		},
		"response_format": map[string]any{"type": "json_schema", "json_schema": map[string]any{
			"name": req.Name, "description": req.Description, "strict": true, "schema": req.Schema,
		}},
	}
	if o.MaxTokens > 0 {
		payload["max_completion_tokens"] = o.MaxTokens
	}
	body, _ := json.Marshal(payload)
	u := strings.TrimRight(o.BaseURL, "/") + "/chat/completions"
	if len(o.Query) > 0 {
		u += "?" + o.Query.Encode()
	}
	hr, err := http.NewRequestWithContext(ctx, http.MethodPost, u, bytes.NewReader(body))
	if err != nil {
		return err
	}
	hr.Header.Set("Content-Type", "application/json")
	switch {
	case o.APIKey != "" && o.KeyHeader != "":
		hr.Header.Set(o.KeyHeader, o.APIKey)
	case o.APIKey != "":
		hr.Header.Set("Authorization", "Bearer "+o.APIKey)
	}
	var resp struct {
		Choices []struct {
			FinishReason string `json:"finish_reason"`
			Message      struct {
				Content *string `json:"content"`
				Refusal *string `json:"refusal"`
			} `json:"message"`
		} `json:"choices"`
	}
	if err := postJSON(o.Client, hr, &resp); err != nil {
		return fmt.Errorf("%s: %w", o.Model, err)
	}
	if len(resp.Choices) == 0 {
		return fmt.Errorf("%s answered with no choice", o.Model)
	}
	c := resp.Choices[0]
	switch {
	case c.Message.Refusal != nil && *c.Message.Refusal != "":
		return fmt.Errorf("%s declined: %s", o.Model, *c.Message.Refusal)
	case c.FinishReason == "length":
		return fmt.Errorf("%s ran out of output tokens before finishing %s", o.Model, req.Name)
	case c.Message.Content == nil:
		return fmt.Errorf("%s answered without %s (finish reason %s)", o.Model, req.Name, c.FinishReason)
	}
	if err := json.Unmarshal([]byte(*c.Message.Content), out); err != nil {
		return fmt.Errorf("%s: %s is not the JSON asked for: %w", o.Model, req.Name, err)
	}
	return nil
}

// postJSON sends a request and decodes a JSON answer; an error status
// carries the start of its body, which says what went wrong.
func postJSON(c *http.Client, r *http.Request, out any) error {
	if c == nil {
		c = &http.Client{Timeout: 10 * time.Minute}
	}
	resp, err := c.Do(r)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	b, err := io.ReadAll(io.LimitReader(resp.Body, 32<<20))
	if err != nil {
		return err
	}
	if resp.StatusCode/100 != 2 {
		return fmt.Errorf("HTTP %d: %s", resp.StatusCode, clip(strings.TrimSpace(string(b)), 400))
	}
	return json.Unmarshal(b, out)
}
