package legacy

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"os"
	"regexp"
	"strings"

	"github.com/anthropics/anthropic-sdk-go/v2/option"
	awsconfig "github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/service/bedrockruntime"
	"golang.org/x/oauth2/google"
	"sigs.k8s.io/yaml"
)

// AgentConfig is one AI agent the legacy tools may send sources to. Keys
// are never in the file: APIKeyEnv names the environment variable that
// holds one.
type AgentConfig struct {
	// Name is how operators pick it (and how the audit log names it).
	Name string `json:"name"`
	// Provider is anthropic, openai (any OpenAI-compatible server: OpenAI,
	// Mistral, vLLM, Ollama...), azure-openai, gemini, vertex or bedrock.
	Provider string `json:"provider"`
	Model    string `json:"model"`
	// BaseURL overrides the provider's API address (required for
	// openai-compatible servers other than OpenAI's, and for Azure).
	BaseURL   string `json:"baseURL,omitempty"`
	APIKeyEnv string `json:"apiKeyEnv,omitempty"`
	// APIVersion is Azure OpenAI's api-version, for deployment URLs that
	// need one.
	APIVersion string `json:"apiVersion,omitempty"`
	// Project and Location are Vertex AI's; Region is Bedrock's.
	Project  string `json:"project,omitempty"`
	Location string `json:"location,omitempty"`
	Region   string `json:"region,omitempty"`
	// MaxTokens caps each answer's output tokens. Unset: 16000 for Claude
	// (on the Claude API or Bedrock), the provider's own default for the
	// others, whose models' caps differ (some Bedrock models refuse more
	// than they allow).
	MaxTokens int `json:"maxTokens,omitempty"`
	// Private says the model runs inside your network (a vLLM or Ollama
	// server of yours): the console tells operators the sources stay there.
	// Turgon takes your word for it.
	Private bool `json:"private,omitempty"`
}

// AgentInfo is what operators and the audit log see of an agent: never a key.
type AgentInfo struct {
	Name     string `json:"name"`
	Provider string `json:"provider"`
	Model    string `json:"model"`
	// Host is where the sources are sent.
	Host    string `json:"host"`
	Private bool   `json:"private"`
	// Credentials says where the agent's credentials come from (the name
	// of a variable, never its value).
	Credentials string `json:"credentials"`
	// Unavailable says why the agent could not be opened (a key not set,
	// no cloud credentials): it is listed, but cannot be asked.
	Unavailable string `json:"unavailable,omitempty"`
}

// Agent is a configured advisor and what it is.
type Agent struct {
	AgentInfo
	Advisor Advisor
}

var agentName = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,39}$`)

// LoadAgents reads an agents file:
//
//	agents:
//	  - name: claude
//	    provider: anthropic
//	    model: claude-opus-5-5
//	  - name: local-llama
//	    provider: openai
//	    baseURL: http://ollama.internal:11434/v1
//	    model: llama3.3
//	    private: true
func LoadAgents(path string) ([]AgentConfig, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var f struct {
		Agents []AgentConfig `json:"agents"`
	}
	if err := yaml.UnmarshalStrict(b, &f); err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	if len(f.Agents) == 0 {
		return nil, fmt.Errorf("%s: no agents", path)
	}
	seen := map[string]bool{}
	for i, a := range f.Agents {
		switch {
		case !agentName.MatchString(a.Name):
			return nil, fmt.Errorf("%s: agent %d: name %q must be lowercase letters, digits and dashes", path, i+1, a.Name)
		case seen[a.Name]:
			return nil, fmt.Errorf("%s: agent %s is listed twice", path, a.Name)
		}
		seen[a.Name] = true
		if _, err := a.info(); err != nil {
			return nil, fmt.Errorf("%s: agent %s: %w", path, a.Name, err)
		}
	}
	return f.Agents, nil
}

// ClaudeAgent is the agent --ai and --legacy-ai stand for.
func ClaudeAgent() AgentConfig {
	return AgentConfig{Name: "claude", Provider: "anthropic", Model: "claude-opus-5-5"}
}

// info checks the configuration and says where sources go.
func (a AgentConfig) info() (AgentInfo, error) {
	base, err := a.endpoint()
	if err != nil {
		return AgentInfo{}, err
	}
	if a.Model == "" {
		return AgentInfo{}, errors.New("model is required")
	}
	u, err := url.Parse(base)
	if err != nil || u.Host == "" || (u.Scheme != "https" && u.Scheme != "http") {
		return AgentInfo{}, fmt.Errorf("baseURL %q is not an http(s) URL", base)
	}
	if u.User != nil {
		return AgentInfo{}, errors.New("baseURL must not carry credentials: use apiKeyEnv")
	}
	if u.Scheme == "http" && !a.Private {
		return AgentInfo{}, errors.New("baseURL is plain http: only a private server may use it (private: true)")
	}
	return AgentInfo{Name: a.Name, Provider: a.Provider, Model: a.Model, Host: u.Host, Private: a.Private, Credentials: a.credentials()}, nil
}

// credentials names where the agent's credentials come from.
func (a AgentConfig) credentials() string {
	switch {
	case a.APIKeyEnv != "":
		return "$" + a.APIKeyEnv
	case a.Provider == "anthropic":
		return "$ANTHROPIC_API_KEY or ant auth login"
	case a.Provider == "vertex":
		return "Google Cloud application default credentials"
	case a.Provider == "bedrock":
		return "the environment's AWS credentials"
	default:
		return "none"
	}
}

// endpoint is the provider's API address: BaseURL, or its default.
func (a AgentConfig) endpoint() (string, error) {
	base := a.BaseURL
	switch a.Provider {
	case "anthropic":
		if base == "" {
			base = "https://api.anthropic.com"
		}
	case "openai":
		if base == "" {
			base = "https://api.openai.com/v1"
		}
	case "azure-openai":
		if base == "" {
			return "", errors.New("azure-openai needs baseURL (https://<resource>.openai.azure.com/openai/v1)")
		}
	case "gemini":
		if base == "" {
			base = "https://generativelanguage.googleapis.com/v1beta"
		}
	case "vertex":
		if a.Project == "" || a.Location == "" {
			return "", errors.New("vertex needs project and location")
		}
		if base == "" {
			host := a.Location + "-aiplatform.googleapis.com"
			if a.Location == "global" {
				host = "aiplatform.googleapis.com"
			}
			base = "https://" + host + "/v1/projects/" + a.Project + "/locations/" + a.Location + "/publishers/google"
		}
	case "bedrock":
		if a.Region == "" {
			return "", errors.New("bedrock needs region")
		}
		if base == "" {
			base = "https://bedrock-runtime." + a.Region + ".amazonaws.com"
		}
	default:
		return "", fmt.Errorf("provider %q is not one of anthropic, openai, azure-openai, gemini, vertex, bedrock", a.Provider)
	}
	return base, nil
}

func (a AgentConfig) key() (string, error) {
	if a.APIKeyEnv == "" {
		return "", nil
	}
	k := os.Getenv(a.APIKeyEnv)
	if k == "" {
		return "", fmt.Errorf("agent %s: %s is not set", a.Name, a.APIKeyEnv)
	}
	return k, nil
}

// Open connects the agent with the environment's credentials.
func (a AgentConfig) Open(ctx context.Context) (Agent, error) {
	info, err := a.info()
	if err != nil {
		return Agent{}, fmt.Errorf("agent %s: %w", a.Name, err)
	}
	key, err := a.key()
	if err != nil {
		return Agent{}, err
	}
	base, _ := a.endpoint()
	var m Model
	switch a.Provider {
	case "anthropic":
		var opts []option.RequestOption
		if a.BaseURL != "" {
			opts = append(opts, option.WithBaseURL(a.BaseURL))
		}
		if key != "" {
			opts = append(opts, option.WithAPIKey(key))
		}
		c := NewClaude(opts...)
		c.Model = a.Model
		if a.MaxTokens > 0 {
			c.MaxTokens = int64(a.MaxTokens)
		}
		m = c
	case "openai":
		m = &OpenAI{BaseURL: base, Model: a.Model, APIKey: key, MaxTokens: a.MaxTokens}
	case "azure-openai":
		if key == "" {
			return Agent{}, fmt.Errorf("agent %s: azure-openai needs apiKeyEnv", a.Name)
		}
		o := &OpenAI{BaseURL: a.BaseURL, Model: a.Model, APIKey: key, KeyHeader: "api-key", MaxTokens: a.MaxTokens}
		if a.APIVersion != "" {
			o.Query = url.Values{"api-version": {a.APIVersion}}
		}
		m = o
	case "gemini":
		if key == "" {
			return Agent{}, fmt.Errorf("agent %s: gemini needs apiKeyEnv (an AI Studio key)", a.Name)
		}
		m = &Gemini{BaseURL: base, Model: a.Model, APIKey: key, MaxTokens: a.MaxTokens}
	case "vertex":
		creds, err := google.FindDefaultCredentials(ctx, "https://www.googleapis.com/auth/cloud-platform")
		if err != nil {
			return Agent{}, fmt.Errorf("agent %s: Google Cloud credentials: %w", a.Name, err)
		}
		m = &Gemini{BaseURL: base, Model: a.Model, MaxTokens: a.MaxTokens, Token: func(context.Context) (string, error) {
			t, err := creds.TokenSource.Token()
			if err != nil {
				return "", err
			}
			return t.AccessToken, nil
		}}
	case "bedrock":
		opts := []func(*awsconfig.LoadOptions) error{awsconfig.WithRegion(a.Region)}
		cfg, err := awsconfig.LoadDefaultConfig(ctx, opts...)
		if err != nil {
			return Agent{}, fmt.Errorf("agent %s: AWS credentials: %w", a.Name, err)
		}
		client := bedrockruntime.NewFromConfig(cfg, func(o *bedrockruntime.Options) {
			if a.BaseURL != "" {
				o.BaseEndpoint = &a.BaseURL
			}
		})
		b := &Bedrock{Client: client, Model: a.Model, MaxTokens: a.MaxTokens}
		if b.MaxTokens == 0 && strings.Contains(a.Model, "anthropic.") {
			b.MaxTokens = 16000
		}
		m = b
	}
	return Agent{AgentInfo: info, Advisor: Advise(m)}, nil
}

// OpenAgentsListed opens each configured agent; one that cannot be opened
// (its key is not set, there are no cloud credentials) is listed with why,
// and no advisor. A configuration error is still an error.
func OpenAgentsListed(ctx context.Context, cfgs []AgentConfig) ([]Agent, error) {
	var out []Agent
	for _, c := range cfgs {
		info, err := c.info()
		if err != nil {
			return nil, fmt.Errorf("agent %s: %w", c.Name, err)
		}
		a, err := c.Open(ctx)
		if err != nil {
			info.Unavailable = err.Error()
			a = Agent{AgentInfo: info}
		}
		out = append(out, a)
	}
	return out, nil
}

// OpenAgents connects each configured agent.
func OpenAgents(ctx context.Context, cfgs []AgentConfig) ([]Agent, error) {
	var out []Agent
	for _, c := range cfgs {
		a, err := c.Open(ctx)
		if err != nil {
			return nil, err
		}
		out = append(out, a)
	}
	return out, nil
}
