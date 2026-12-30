package inspector_test

import (
	"bufio"
	"context"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/lucasdevco/tokenhub/internal/infra/db/sqlite"
	"github.com/lucasdevco/tokenhub/internal/obslog"
	"github.com/lucasdevco/tokenhub/internal/transport/inspector"
)

func openTestObsLog(t *testing.T, archiveDir string) (*obslog.Service, *obslog.LiveHub) {
	t.Helper()
	ctx := context.Background()
	raw, err := sqlite.OpenRaw(filepath.Join(t.TempDir(), obslog.DefaultLocalDBFilename))
	if err != nil {
		t.Fatalf("OpenRaw: %v", err)
	}
	store, err := obslog.OpenLocalStore(ctx, raw)
	if err != nil {
		_ = raw.Close()
		t.Fatalf("OpenLocalStore: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })

	var archiveStore obslog.ObjectStore
	if archiveDir != "" {
		fs, err := obslog.NewFSObjectStore(archiveDir)
		if err != nil {
			t.Fatalf("NewFSObjectStore: %v", err)
		}
		archiveStore = fs
	}
	live := obslog.NewLiveHub(true, obslog.DefaultLocalMaxPayloadBytes)
	svc, err := obslog.NewService(obslog.Options{
		Store:           store,
		ArchiveStore:    archiveStore,
		CapturePayloads: true,
		MaxPayloadBytes: obslog.DefaultLocalMaxPayloadBytes,
		OnChange:        live.NotifyChange,
	})
	if err != nil {
		t.Fatalf("NewService: %v", err)
	}
	return svc, live
}

func TestLogHandlerListsPersistedAndArchivedPayloads(t *testing.T) {
	ctx := context.Background()
	archiveDir := filepath.Join(t.TempDir(), "archives")
	svc, live := openTestObsLog(t, archiveDir)

	now := time.Now().UTC()
	if err := svc.Record(ctx, obslog.RecordInput{
		RequestID:       "req-db-1",
		TenantID:        "local",
		ChannelID:       "openai",
		ChannelName:     "OpenAI",
		Protocol:        "openai_chat",
		Model:           "gpt-4o",
		Method:          http.MethodPost,
		Path:            "/v1/chat/completions",
		StatusCode:      http.StatusOK,
		InputTokens:     12,
		OutputTokens:    8,
		DurationMs:      120,
		RequestHeaders:  http.Header{"Authorization": {"Bearer sk-synthetic-secret"}, "Content-Type": {"application/json"}},
		RequestBody:     []byte(`{"model":"gpt-4o","messages":[{"role":"user","content":"hi"}]}`),
		ResponseHeaders: map[string]string{"Content-Type": "application/json"},
		ResponseBody:    []byte(`{"choices":[{"message":{"content":"hello from sqlite"}}]}`),
		StartedAt:       now.Add(-2 * time.Second).UnixMilli(),
		CompletedAt:     now.Add(-1 * time.Second).UnixMilli(),
	}); err != nil {
		t.Fatalf("Record: %v", err)
	}

	h := inspector.NewLogHandler(svc, live, nil)

	// 1. GET /api/requests
	w := httptest.NewRecorder()
	h.ServeHTTP(w, httptest.NewRequest("GET", "http://127.0.0.1/api/requests?hours=24", nil))
	if w.Code != http.StatusOK {
		t.Fatalf("GET /api/requests = %d: %s", w.Code, w.Body.String())
	}
	var page struct {
		Total int64 `json:"total"`
		All   int64 `json:"all"`
		Items []struct {
			Key          string `json:"key"`
			State        string `json:"state"`
			RequestFile  string `json:"request_file"`
			ResponseFile string `json:"response_file"`
		} `json:"items"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &page); err != nil {
		t.Fatalf("decode page: %v", err)
	}
	if page.Total != 1 || page.All != 1 || len(page.Items) != 1 || page.Items[0].Key != "req-db-1" {
		t.Fatalf("unexpected page: %+v", page)
	}
	if page.Items[0].ResponseFile != "req-db-1.resp.bin" {
		t.Fatalf("unexpected response file name: %+v", page.Items[0])
	}

	// 2. GET /api/requests/{key}
	w = httptest.NewRecorder()
	h.ServeHTTP(w, httptest.NewRequest("GET", "http://127.0.0.1/api/requests/req-db-1", nil))
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `"gpt-4o"`) {
		t.Fatalf("GET /api/requests/req-db-1 = %d: %s", w.Code, w.Body.String())
	}

	// 3. GET /api/file returns redacted HTTP wire text from SQLite.
	w = httptest.NewRecorder()
	h.ServeHTTP(w, httptest.NewRequest("GET", "http://127.0.0.1/api/file?name=req-db-1.req.bin&download=1", nil))
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), "[REDACTED]") || strings.Contains(w.Body.String(), "sk-synthetic-secret") {
		t.Fatalf("GET /api/file req = %d: %s", w.Code, w.Body.String())
	}

	// 4. Archive payload to local FSObjectStore and verify /api/file transparently reads from archive.
	rep, err := svc.Archive(ctx, now.UnixMilli(), 100)
	if err != nil || rep.Archived != 1 || rep.RemainingPayloads != 0 {
		t.Fatalf("Archive: rep=%+v err=%v", rep, err)
	}
	w = httptest.NewRecorder()
	h.ServeHTTP(w, httptest.NewRequest("GET", "http://127.0.0.1/api/file?name=req-db-1.resp.bin&download=1", nil))
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), "hello from sqlite") {
		t.Fatalf("GET /api/file after archive = %d: %s", w.Code, w.Body.String())
	}
}

func TestLogHandlerInMemoryLiveTailAndSecurityGuards(t *testing.T) {
	svc, live := openTestObsLog(t, "")
	h := inspector.NewLogHandler(svc, live, nil)

	// Security guards: non-loopback host, POST method, cross-origin denied.
	for _, r := range []*http.Request{
		httptest.NewRequest("GET", "http://evil.test/api/files", nil),
		httptest.NewRequest("POST", "http://127.0.0.1/api/files", nil),
	} {
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		if w.Code != http.StatusForbidden && w.Code != http.StatusMethodNotAllowed {
			t.Fatalf("unsafe request accepted: %d", w.Code)
		}
	}
	req := httptest.NewRequest("GET", "http://127.0.0.1/api/files", nil)
	req.Header.Set("Origin", "https://evil.test")
	w := httptest.NewRecorder()
	h.ServeHTTP(w, req)
	if w.Code != http.StatusForbidden {
		t.Fatalf("cross-origin request accepted: %d", w.Code)
	}

	// Start an in-flight session in LiveHub and follow it via /api/tail SSE.
	sess := live.Begin(obslog.LiveInit{
		RequestID:      "req-live-1",
		ChannelID:      "openai",
		ChannelName:    "OpenAI",
		Method:         http.MethodPost,
		Path:           "/v1/chat/completions",
		Model:          "gpt-4o",
		RequestHeaders: http.Header{"Content-Type": {"application/json"}},
		RequestBody:    []byte(`{"stream":true}`),
		StartedAt:      time.Now().UTC(),
	})
	if sess == nil {
		t.Fatal("expected live session")
	}

	srv := httptest.NewServer(h)
	defer srv.Close()

	// Verify active session appears in /api/requests?state=unfinished.
	resp, err := http.Get(srv.URL + "/api/requests?state=unfinished")
	if err != nil || resp.StatusCode != http.StatusOK {
		t.Fatalf("GET unfinished failed: resp=%v err=%v", resp, err)
	}
	var unfinishedPage struct {
		Unfinished int64 `json:"unfinished"`
		Items      []struct {
			Key   string `json:"key"`
			State string `json:"state"`
		} `json:"items"`
	}
	_ = json.NewDecoder(resp.Body).Decode(&unfinishedPage)
	resp.Body.Close()
	if unfinishedPage.Unfinished != 1 || len(unfinishedPage.Items) != 1 || unfinishedPage.Items[0].State != "in_progress" {
		t.Fatalf("unexpected unfinished page: %+v", unfinishedPage)
	}

	// Connect SSE tail and stream live chunks from memory, then finish.
	tailResp, err := http.Get(srv.URL + "/api/tail?name=req-live-1.resp.bin&offset=0")
	if err != nil || tailResp.StatusCode != http.StatusOK {
		t.Fatalf("GET /api/tail failed: resp=%v err=%v", tailResp, err)
	}
	defer tailResp.Body.Close()

	go func() {
		sess.WriteResponseHeader(http.StatusOK, map[string]string{"Content-Type": "text/event-stream"})
		sess.WriteResponseChunk([]byte("data: live-delta\n\n"))
		sess.Finish()
	}()

	reader := bufio.NewReader(tailResp.Body)
	var received strings.Builder
	sawEnd := false
	for !sawEnd {
		eventKind, payload, err := readSSE(reader)
		if err != nil {
			t.Fatalf("readSSE: %v", err)
		}
		switch eventKind {
		case "chunk":
			var chunk struct {
				Data string `json:"data"`
			}
			_ = json.Unmarshal(payload, &chunk)
			decoded, _ := base64.StdEncoding.DecodeString(chunk.Data)
			received.Write(decoded)
		case "end":
			sawEnd = true
		}
	}
	if !strings.Contains(received.String(), "HTTP/1.1 200 OK") || !strings.Contains(received.String(), "data: live-delta") {
		t.Fatalf("unexpected live tail stream: %q", received.String())
	}
}

func readSSE(r *bufio.Reader) (string, []byte, error) {
	var kind string
	var data []byte
	for {
		line, err := r.ReadString('\n')
		if err != nil {
			return "", nil, err
		}
		line = strings.TrimRight(line, "\r\n")
		if line == "" {
			if kind != "" || len(data) > 0 {
				return kind, data, nil
			}
			continue
		}
		if strings.HasPrefix(line, "event: ") {
			kind = strings.TrimPrefix(line, "event: ")
		} else if strings.HasPrefix(line, "data: ") {
			data = []byte(strings.TrimPrefix(line, "data: "))
		}
	}
}
