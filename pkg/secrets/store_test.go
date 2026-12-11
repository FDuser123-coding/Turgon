package secrets

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
)

// kvStore is a KV v2 mount that honours check-and-set.
type kvStore struct {
	mu      sync.Mutex
	data    map[string]map[string]any
	version map[string]int
	writes  []map[string]any
}

func (k *kvStore) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	k.mu.Lock()
	defer k.mu.Unlock()
	if r.Header.Get("X-Vault-Token") != "root" {
		w.WriteHeader(http.StatusForbidden)
		_, _ = w.Write([]byte(`{"errors":["permission denied"]}`))
		return
	}
	path := strings.TrimPrefix(r.URL.Path, "/v1/secret/data/")
	switch r.Method {
	case http.MethodGet:
		d, ok := k.data[path]
		if !ok {
			w.WriteHeader(http.StatusNotFound)
			_, _ = w.Write([]byte(`{"errors":[]}`))
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"data": map[string]any{"data": d, "metadata": map[string]any{"version": k.version[path]}}})
	case http.MethodPost:
		var in struct {
			Data    map[string]any `json:"data"`
			Options map[string]int `json:"options"`
		}
		_ = json.NewDecoder(r.Body).Decode(&in)
		if cas, ok := in.Options["cas"]; ok && cas != k.version[path] {
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte(`{"errors":["check-and-set parameter did not match the current version"]}`))
			return
		}
		k.data[path] = in.Data
		k.version[path]++
		k.writes = append(k.writes, in.Data)
		_, _ = w.Write([]byte(`{"data":{}}`))
	}
}

func TestStoreKeepsOtherKeysAndChecksTheVersion(t *testing.T) {
	kv := &kvStore{data: map[string]map[string]any{"erp/one": {"other": "kept"}}, version: map[string]int{"erp/one": 4}}
	srv := httptest.NewServer(kv)
	defer srv.Close()
	o, err := NewOpenBao(Config{Address: srv.URL, Auth: "token", Token: "root"})
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	if err := o.Store(ctx, "openbao://erp/one/login", `{"UserName":"turgon","Password":"p4ss"}`); err != nil {
		t.Fatal(err)
	}
	got := kv.data["erp/one"]
	login, _ := got["login"].(map[string]any)
	if got["other"] != "kept" || login["UserName"] != "turgon" || kv.version["erp/one"] != 5 {
		t.Fatalf("stored %v, version %d", got, kv.version["erp/one"])
	}
	// What was stored is what Resolve reads back.
	if v, err := o.Resolve(ctx, "openbao://erp/one/login"); err != nil || !strings.Contains(v, `"Password":"p4ss"`) {
		t.Fatalf("resolve: %q %v", v, err)
	}
	// A new secret is written only if nobody created it meanwhile.
	if err := o.Store(ctx, "openbao://shop/token", "shpat_1"); err != nil || kv.data["shop"]["token"] != "shpat_1" {
		t.Fatalf("new: %v %v", kv.data["shop"], err)
	}
	kv.version["erp/two"] = 1 // created by someone else between the read and the write
	kv.data["erp/two"] = nil
	delete(kv.data, "erp/two")
	if err := o.Store(ctx, "openbao://erp/two/key", "x"); err == nil || strings.Contains(err.Error(), "x\"") {
		t.Fatalf("a lost update was not refused: %v", err)
	}
	if err := o.Store(ctx, "s3://nope/key", "v"); err == nil {
		t.Fatal("a reference OpenBao does not read was accepted")
	}
}

// Create never replaces a credential already stored.
func TestCreateNeverReplaces(t *testing.T) {
	kv := &kvStore{data: map[string]map[string]any{"turgon-console/erp/one": {"login": "live"}}, version: map[string]int{"turgon-console/erp/one": 1}}
	srv := httptest.NewServer(kv)
	defer srv.Close()
	o, err := NewOpenBao(Config{Address: srv.URL, Auth: "token", Token: "root"})
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	if err := o.Create(ctx, "openbao://turgon-console/erp/one/login", "attacker"); !errors.Is(err, ErrExists) || kv.data["turgon-console/erp/one"]["login"] != "live" {
		t.Fatalf("replaced: %v %v", err, kv.data)
	}
	if err := o.Create(ctx, "openbao://turgon-console/erp/one/other", "x"); err != nil || kv.data["turgon-console/erp/one"]["login"] != "live" {
		t.Fatalf("another key: %v %v", err, kv.data)
	}
	if err := o.Create(ctx, "openbao://turgon-console/shop/token", "t"); err != nil {
		t.Fatal(err)
	}
}
