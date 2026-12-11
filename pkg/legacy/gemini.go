package legacy

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"strings"
)

// Gemini is a Model on Google's Gemini API, with an API key from Google AI
// Studio, or on Vertex AI with a Google Cloud access token.
type Gemini struct {
	// BaseURL is https://generativelanguage.googleapis.com/v1beta for AI
	// Studio, or for Vertex AI
	// https://<location>-aiplatform.googleapis.com/v1/projects/<project>/locations/<location>/publishers/google.
	BaseURL string
	Model   string
	// APIKey is AI Studio's key (x-goog-api-key).
	APIKey string
	// Token returns a bearer token for Vertex AI.
	Token func(context.Context) (string, error)
	// MaxTokens caps the answer (maxOutputTokens); 0 leaves the default.
	MaxTokens int
	Client    *http.Client
}

func (g *Gemini) Answer(ctx context.Context, req Request, out any) error {
	gen := map[string]any{
		"responseMimeType":   "application/json",
		"responseJsonSchema": req.Schema,
	}
	if g.MaxTokens > 0 {
		gen["maxOutputTokens"] = g.MaxTokens
	}
	body, _ := json.Marshal(map[string]any{
		"systemInstruction": map[string]any{"parts": []map[string]string{{"text": req.System}}},
		"contents":          []map[string]any{{"role": "user", "parts": []map[string]string{{"text": req.Prompt}}}},
		"generationConfig":  gen,
	})
	u := strings.TrimRight(g.BaseURL, "/") + "/models/" + url.PathEscape(g.Model) + ":generateContent"
	hr, err := http.NewRequestWithContext(ctx, http.MethodPost, u, bytes.NewReader(body))
	if err != nil {
		return err
	}
	hr.Header.Set("Content-Type", "application/json")
	if g.APIKey != "" {
		hr.Header.Set("x-goog-api-key", g.APIKey)
	}
	if g.Token != nil {
		tok, err := g.Token(ctx)
		if err != nil {
			return fmt.Errorf("%s: Google Cloud credentials: %w", g.Model, err)
		}
		hr.Header.Set("Authorization", "Bearer "+tok)
	}
	var resp struct {
		PromptFeedback struct {
			BlockReason string `json:"blockReason"`
		} `json:"promptFeedback"`
		Candidates []struct {
			FinishReason string `json:"finishReason"`
			Content      struct {
				Parts []struct {
					Text    string `json:"text"`
					Thought bool   `json:"thought"`
				} `json:"parts"`
			} `json:"content"`
		} `json:"candidates"`
	}
	if err := postJSON(g.Client, hr, &resp); err != nil {
		return fmt.Errorf("%s: %w", g.Model, err)
	}
	if r := resp.PromptFeedback.BlockReason; r != "" {
		return fmt.Errorf("%s declined the request: %s", g.Model, r)
	}
	if len(resp.Candidates) == 0 {
		return fmt.Errorf("%s answered with no candidate", g.Model)
	}
	c := resp.Candidates[0]
	var text strings.Builder
	for _, p := range c.Content.Parts {
		if !p.Thought {
			text.WriteString(p.Text)
		}
	}
	switch c.FinishReason {
	case "STOP", "":
	case "MAX_TOKENS":
		return fmt.Errorf("%s ran out of output tokens before finishing %s", g.Model, req.Name)
	default:
		return fmt.Errorf("%s stopped: %s", g.Model, c.FinishReason)
	}
	if err := json.Unmarshal([]byte(text.String()), out); err != nil {
		return fmt.Errorf("%s: %s is not the JSON asked for: %w", g.Model, req.Name, err)
	}
	return nil
}
