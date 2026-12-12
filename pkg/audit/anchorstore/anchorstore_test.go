package anchorstore

import (
	"context"
	"crypto/ed25519"
	"encoding/xml"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/fduser123-coding/turgon/pkg/audit"
)

// fakeS3 serves PutObject, GetObject and ListObjectsV2 (one key per page,
// so paging is exercised), path-style, for one bucket.
type fakeS3 struct {
	mu      sync.Mutex
	objects map[string][]byte
}

func (f *fakeS3) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	bucket, key, _ := strings.Cut(strings.TrimPrefix(r.URL.Path, "/"), "/")
	if bucket != "anchors" {
		http.Error(w, "<Error><Code>NoSuchBucket</Code></Error>", http.StatusNotFound)
		return
	}
	switch {
	case r.Method == http.MethodPut && key != "":
		if _, ok := f.objects[key]; ok && r.Header.Get("If-None-Match") == "*" {
			w.WriteHeader(http.StatusPreconditionFailed)
			return
		}
		b, _ := io.ReadAll(r.Body)
		f.objects[key] = b
		w.Header().Set("ETag", `"x"`)
	case r.Method == http.MethodGet && key == "" && r.URL.Query().Get("list-type") == "2":
		prefix := r.URL.Query().Get("prefix")
		var keys []string
		for k := range f.objects {
			if strings.HasPrefix(k, prefix) {
				keys = append(keys, k)
			}
		}
		sort.Strings(keys)
		start, _ := strconv.Atoi(r.URL.Query().Get("continuation-token"))
		type content struct{ Key string }
		out := struct {
			XMLName               xml.Name `xml:"ListBucketResult"`
			Contents              []content
			IsTruncated           bool
			NextContinuationToken string `xml:",omitempty"`
		}{}
		if start < len(keys) {
			out.Contents = []content{{keys[start]}}
		}
		if start+1 < len(keys) {
			out.IsTruncated, out.NextContinuationToken = true, strconv.Itoa(start+1)
		}
		w.Header().Set("Content-Type", "application/xml")
		_ = xml.NewEncoder(w).Encode(out)
	case r.Method == http.MethodGet && key != "":
		b, ok := f.objects[key]
		if !ok {
			http.Error(w, "<Error><Code>NoSuchKey</Code></Error>", http.StatusNotFound)
			return
		}
		_, _ = w.Write(b)
	default:
		http.Error(w, "unsupported", http.StatusBadRequest)
	}
}

func TestBucketThroughTheS3API(t *testing.T) {
	fake := &fakeS3{objects: map[string][]byte{}}
	srv := httptest.NewServer(fake)
	t.Cleanup(srv.Close)
	t.Setenv("AWS_ENDPOINT_URL_S3", srv.URL)
	t.Setenv("AWS_ACCESS_KEY_ID", "minio")
	t.Setenv("AWS_SECRET_ACCESS_KEY", "minio-secret")
	t.Setenv("AWS_REGION", "eu-south-1")
	ctx := context.Background()
	store, err := Open(ctx, "s3://anchors/turgon/prod/")
	if err != nil {
		t.Fatal(err)
	}
	_, priv, _ := ed25519.GenerateKey(nil)
	t0 := time.Date(2026, 12, 12, 9, 0, 0, 0, time.UTC)
	// Appended out of order on purpose: listing sorts by entry.
	for _, a := range []audit.Anchor{
		audit.SignAnchor(12, "h12", t0.Add(time.Hour), "k", priv),
		audit.SignAnchor(3, "h3", t0, "k", priv),
		audit.SignAnchor(12, "h12", t0.Add(2*time.Hour), "k", priv), // nothing new written: same entry, later
	} {
		if err := store.Append(ctx, a); err != nil {
			t.Fatal(err)
		}
	}
	got, err := store.List(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 3 || got[0].Seq != 3 || got[1].Seq != 12 || !got[2].Time.After(got[1].Time) {
		t.Fatalf("listed %+v", got)
	}
	for k := range fake.objects {
		if !strings.HasPrefix(k, "turgon/prod/0000000000000000") || !strings.HasSuffix(k, ".json") {
			t.Fatalf("object name %q", k)
		}
	}
	keys := map[string]ed25519.PublicKey{"k": priv.Public().(ed25519.PublicKey)}
	hashes := map[uint64]string{3: "h3", 12: "h12"}
	if err := audit.CheckAnchors(got, keys, 12, func(s uint64) (string, bool, error) { h, ok := hashes[s]; return h, ok, nil }); err != nil {
		t.Fatal(err)
	}
	if _, err := Open(ctx, "s3://"); err == nil {
		t.Fatal("a URL without a bucket was accepted")
	}
}

func TestFileStore(t *testing.T) {
	ctx := context.Background()
	store, _ := Open(ctx, filepath.Join(t.TempDir(), "anchors.jsonl"))
	_, priv, _ := ed25519.GenerateKey(nil)
	for i := uint64(1); i <= 2; i++ {
		if err := store.Append(ctx, audit.SignAnchor(i, "h", time.Now(), "k", priv)); err != nil {
			t.Fatal(err)
		}
	}
	if got, err := store.List(ctx); err != nil || len(got) != 2 {
		t.Fatalf("%v %v", got, err)
	}
}
