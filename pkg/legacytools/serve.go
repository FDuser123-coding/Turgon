package legacytools

import (
	"context"
	"errors"
	"net/http"
	"strings"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/fduser123-coding/turgon/pkg/agent"
)

const (
	a2aBase     = "/a2a"
	actorHeader = "X-Turgon-Legacy-Actor"
	// bodyLimit is the sources' limit and room for the JSON around them.
	bodyLimit = 3 * (8 << 20)
)

const instructions = "Tools that read legacy sources (COBOL, copybooks, SQL DDL, RPG) and draft how Turgon connects to them. " +
	"You are the one who reads the programs: call legacy_analyze, read each program's logic, then call it again with your suggestions to draft the mappings; " +
	"call legacy_translate for the scaffold and the logic, then again with your translation. Everything returned is a draft for a person to review. Calls are audited."

// NewMCPServer is an MCP server with the legacy tools.
func NewMCPServer(version string, opts Options) *mcp.Server {
	s := mcp.NewServer(&mcp.Implementation{Name: "turgon-legacy", Title: "Turgon legacy code tools", Version: version},
		&mcp.ServerOptions{Instructions: instructions})
	Register(s, opts)
	return s
}

// actorOf names an authenticated agent for the audit log.
func actorOf(id agent.Identity) string {
	if id.OnBehalfOf != "" {
		return id.Agent + " for " + id.OnBehalfOf
	}
	return id.Agent
}

// Handler serves the tools over HTTP to authenticated agents: MCP
// (streamable HTTP) at any path but /a2a, and A2A at /a2a, with its agent
// card at /a2a/.well-known/agent-card.json. a2aURL is the A2A endpoint's
// public URL for the card ("" for the request's own).
func Handler(auth agent.Authenticator, version, a2aURL string, opts Options) http.Handler {
	opts.Caller = func(_ context.Context, req *mcp.CallToolRequest) (string, error) {
		if req.Extra == nil || req.Extra.Header.Get(actorHeader) == "" {
			return "", errors.New("not authenticated")
		}
		return req.Extra.Header.Get(actorHeader), nil
	}
	m := NewMCPServer(version, opts)
	mcpHTTP := mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return m }, &mcp.StreamableHTTPOptions{Stateless: true, MaxRequestBodyBytes: bodyLimit})
	a2aHTTP := A2A(a2aBase, a2aURL, version, opts)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/healthz" {
			_, _ = w.Write([]byte("ok\n"))
			return
		}
		id, err := auth.Authenticate(r)
		if err != nil || id.Agent == "" {
			http.Error(w, "agents reach Turgon through the agent gateway", http.StatusUnauthorized)
			return
		}
		r.Body = http.MaxBytesReader(w, r.Body, bodyLimit)
		actor := actorOf(id)
		if r.URL.Path == a2aBase || strings.HasPrefix(r.URL.Path, a2aBase+"/") {
			a2aHTTP.ServeHTTP(w, r.WithContext(WithActor(r.Context(), actor)))
			return
		}
		r = r.Clone(r.Context())
		r.Header.Del(actorHeader)
		r.Header.Set(actorHeader, actor)
		mcpHTTP.ServeHTTP(w, r)
	})
}
