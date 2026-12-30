package obslog

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"
)

func TestMemoryAndFSObjectStore(t *testing.T) {
	ctx := context.Background()

	mem := NewMemoryObjectStore()
	if err := mem.Put(ctx, "archives/2026/01/01/r1.json", []byte(`{"ok":true}`), "application/json"); err != nil {
		t.Fatalf("mem put: %v", err)
	}
	got, err := mem.Get(ctx, "archives/2026/01/01/r1.json")
	if err != nil || string(got) != `{"ok":true}` {
		t.Fatalf("mem get: got=%q err=%v", string(got), err)
	}
	if _, err := mem.Get(ctx, "missing"); !os.IsNotExist(err) {
		t.Fatalf("expected os.ErrNotExist, got %v", err)
	}

	fsStore, err := NewFSObjectStore(t.TempDir())
	if err != nil {
		t.Fatalf("NewFSObjectStore: %v", err)
	}
	if err := fsStore.Put(ctx, "archives/2026/01/01/r2.json", []byte(`{"fs":true}`), "application/json"); err != nil {
		t.Fatalf("fs put: %v", err)
	}
	got, err = fsStore.Get(ctx, "archives/2026/01/01/r2.json")
	if err != nil || string(got) != `{"fs":true}` {
		t.Fatalf("fs get: got=%q err=%v", string(got), err)
	}
	if err := fsStore.Put(ctx, "../escape.json", []byte("bad"), "application/json"); err == nil {
		t.Fatal("expected path traversal key to be rejected")
	}
}

func TestS3ObjectStoreSigV4PutAndGet(t *testing.T) {
	stored := map[string][]byte{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		auth := r.Header.Get("Authorization")
		if !strings.HasPrefix(auth, "AWS4-HMAC-SHA256 Credential=test-ak/20260401/us-west-2/s3/aws4_request") {
			http.Error(w, "bad sigv4: "+auth, http.StatusForbidden)
			return
		}
		switch r.Method {
		case http.MethodPut:
			body, _ := io.ReadAll(r.Body)
			stored[r.URL.Path] = body
			w.WriteHeader(http.StatusOK)
		case http.MethodGet:
			data, ok := stored[r.URL.Path]
			if !ok {
				http.NotFound(w, r)
				return
			}
			_, _ = w.Write(data)
		default:
			w.WriteHeader(http.StatusMethodNotAllowed)
		}
	}))
	defer srv.Close()

	store := &S3ObjectStore{
		Endpoint:        srv.URL,
		Bucket:          "tokenhub-test",
		Region:          "us-west-2",
		AccessKeyID:     "test-ak",
		SecretAccessKey: "test-sk",
		HTTPClient:      srv.Client(),
		Now:             func() time.Time { return time.Date(2026, 4, 1, 12, 0, 0, 0, time.UTC) },
	}
	ctx := context.Background()
	if err := store.Put(ctx, "archives/2026/04/01/req-1.json", []byte(`{"s3":true}`), "application/json"); err != nil {
		t.Fatalf("s3 put: %v", err)
	}
	got, err := store.Get(ctx, "archives/2026/04/01/req-1.json")
	if err != nil || string(got) != `{"s3":true}` {
		t.Fatalf("s3 get: got=%q err=%v", string(got), err)
	}
	if _, err := store.Get(ctx, "archives/missing.json"); !os.IsNotExist(err) {
		t.Fatalf("expected os.ErrNotExist for 404, got %v", err)
	}
}
