package console

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"
)

// CatalogRepo is where the console proposes new catalog files: a GitHub
// repository, as pull requests against its base branch, never pushed to
// it. The token needs contents and pull requests write on that repository
// only (a fine-grained token, or a GitHub App's).
type CatalogRepo struct {
	// Repo is "owner/name".
	Repo string
	// Base is the branch pull requests target (main).
	Base string
	// Dir is the catalog's directory in the repository ("examples", or ""
	// for its root): files go under its connections/, mappings/, recipes/.
	Dir   string
	Token string
	// API is GitHub's REST API (https://api.github.com, or a GitHub
	// Enterprise Server's /api/v3).
	API    string
	Client *http.Client
}

// CatalogFile is a file proposed to the catalog, by path under Dir.
type CatalogFile struct {
	Path    string
	Content string
}

// Propose opens a pull request adding the files on a new branch, and
// returns its URL. It refuses to overwrite a file the base branch has.
func (c CatalogRepo) Propose(ctx context.Context, branch, title, body string, files []CatalogFile) (string, error) {
	var ref struct {
		Object struct {
			SHA string `json:"sha"`
		} `json:"object"`
	}
	if err := c.call(ctx, http.MethodGet, "git/ref/heads/"+c.Base, nil, &ref); err != nil {
		return "", fmt.Errorf("the base branch %s: %w", c.Base, err)
	}
	for _, f := range files {
		// Missing on the base branch, or the pull request would replace it.
		err := c.call(ctx, http.MethodGet, "contents/"+c.path(f.Path)+"?ref="+url.QueryEscape(c.Base), nil, nil)
		if err == nil {
			return "", fmt.Errorf("%s is already in the catalog: rename the connection", c.path(f.Path))
		}
		if !strings.Contains(err.Error(), "HTTP 404") {
			return "", err
		}
	}
	if err := c.call(ctx, http.MethodPost, "git/refs", map[string]string{"ref": "refs/heads/" + branch, "sha": ref.Object.SHA}, nil); err != nil {
		return "", fmt.Errorf("creating branch %s: %w", branch, err)
	}
	for _, f := range files {
		put := map[string]string{"message": "Add " + c.path(f.Path), "branch": branch,
			"content": base64.StdEncoding.EncodeToString([]byte(f.Content))}
		if err := c.call(ctx, http.MethodPut, "contents/"+c.path(f.Path), put, nil); err != nil {
			return "", fmt.Errorf("adding %s: %w", c.path(f.Path), err)
		}
	}
	var pr struct {
		HTMLURL string `json:"html_url"`
	}
	if err := c.call(ctx, http.MethodPost, "pulls", map[string]any{"title": title, "head": branch, "base": c.Base, "body": body}, &pr); err != nil {
		return "", fmt.Errorf("opening the pull request: %w", err)
	}
	return pr.HTMLURL, nil
}

func (c CatalogRepo) path(p string) string {
	if c.Dir == "" {
		return p
	}
	return strings.Trim(c.Dir, "/") + "/" + p
}

func (c CatalogRepo) call(ctx context.Context, method, path string, in, out any) error {
	var body io.Reader
	if in != nil {
		b, err := json.Marshal(in)
		if err != nil {
			return err
		}
		body = bytes.NewReader(b)
	}
	api := c.API
	if api == "" {
		api = "https://api.github.com"
	}
	req, err := http.NewRequestWithContext(ctx, method, strings.TrimRight(api, "/")+"/repos/"+c.Repo+"/"+path, body)
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+c.Token)
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("X-GitHub-Api-Version", "2022-11-28")
	if in != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	client := c.Client
	if client == nil {
		client = &http.Client{Timeout: 30 * time.Second}
	}
	res, err := client.Do(req)
	if err != nil {
		return err
	}
	defer res.Body.Close()
	data, _ := io.ReadAll(io.LimitReader(res.Body, 1<<20))
	if res.StatusCode >= 300 {
		var e struct {
			Message string `json:"message"`
		}
		_ = json.Unmarshal(data, &e)
		return fmt.Errorf("GitHub answered HTTP %d: %s", res.StatusCode, e.Message)
	}
	if out != nil {
		return json.Unmarshal(data, out)
	}
	return nil
}
