package agent

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/fduser123-coding/turgon/pkg/audit"
	"github.com/fduser123-coding/turgon/pkg/compiler"
)

// countingBody is a request body of n bytes: a JSON-RPC request whose
// params carry a huge string. It counts what the server read.
type countingBody struct {
	r    io.Reader
	read int64
}

func (c *countingBody) Read(p []byte) (int, error) {
	n, err := c.r.Read(p)
	c.read += int64(n)
	return n, err
}

func (*countingBody) Close() error { return nil }

type repeat byte

func (r repeat) Read(p []byte) (int, error) {
	for i := range p {
		p[i] = byte(r)
	}
	return len(p), nil
}

// An agent's A2A request is read up to a limit, as its MCP requests are:
// one huge request must not make the server read (and hold) it all.
func TestA2ARequestBodyIsBounded(t *testing.T) {
	s, err := New(context.Background(), &compiler.RuntimeSpec{}, Options{Audit: audit.New(io.Discard), Auth: DevAuth{Identity: Identity{Agent: "a", Roles: []string{"integration-reader"}}}})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	const size = 64 << 20
	prefix := `{"jsonrpc":"2.0","id":1,"method":"message/send","params":{"message":{"kind":"message","messageId":"m","role":"user","parts":[{"kind":"text","text":"`
	body := &countingBody{r: io.MultiReader(strings.NewReader(prefix), io.LimitReader(repeat('a'), size), strings.NewReader(`"}]}}}`))}
	req := httptest.NewRequest(http.MethodPost, "/a2a", nil)
	req.Body = body
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	s.ServeHTTP(w, req)
	if body.read > maxRequestBody+64<<10 {
		t.Fatalf("the server read %d bytes of one request", body.read)
	}
}
