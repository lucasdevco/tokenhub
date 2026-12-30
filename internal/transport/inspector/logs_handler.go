package inspector

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/lucasdevco/tokenhub/internal/obslog"
)

func loopback(host string) bool {
	ip := net.ParseIP(host)
	return host == "localhost" || (ip != nil && ip.IsLoopback())
}

type logMetadataView struct {
	ID                string `json:"id,omitempty"`
	Provider          string `json:"provider,omitempty"`
	UserAgent         string `json:"user_agent,omitempty"`
	Method            string `json:"method,omitempty"`
	TargetURL         string `json:"target_url,omitempty"`
	SourceURL         string `json:"source_url,omitempty"`
	ResponseStatus    int    `json:"response_status_code,omitempty"`
	Model             string `json:"model,omitempty"`
	InputTokens       *int64 `json:"input_tokens,omitempty"`
	OutputTokens      *int64 `json:"output_tokens,omitempty"`
	TimeToFirstToken  *int64 `json:"time_to_first_token_ms,omitempty"`
	PayloadState      string `json:"payload_state,omitempty"`
	ArchiveKey        string `json:"archive_key,omitempty"`
}

type transactionView struct {
	Key           string          `json:"key"`
	Metadata      logMetadataView `json:"metadata"`
	Started       string          `json:"started"`
	State         string          `json:"state"`
	RequestFile   string          `json:"request_file,omitempty"`
	ResponseFile  string          `json:"response_file,omitempty"`
	RequestBytes  int64           `json:"request_bytes"`
	ResponseBytes int64           `json:"response_bytes"`
	DurationMs    int64           `json:"duration_ms"`
	Problems      []string        `json:"problems,omitempty"`
}

type histogramBucketView struct {
	Started string `json:"started"`
	Count   int64  `json:"count"`
}

type requestHistogramView struct {
	Buckets         []histogramBucketView `json:"buckets"`
	IntervalSeconds int64                 `json:"interval_seconds"`
	Total           int64                 `json:"total"`
}

type requestPageView struct {
	Histogram  requestHistogramView `json:"histogram"`
	Items      []transactionView    `json:"items"`
	Total      int64                `json:"total"`
	All        int64                `json:"all"`
	Unfinished int64                `json:"unfinished"`
	Errors     int64                `json:"errors"`
	NextCursor string               `json:"next_cursor,omitempty"`
}

type captureFileView struct {
	Name     string `json:"name"`
	Size     int64  `json:"size"`
	Modified string `json:"modified"`
}

type filePageView struct {
	Items      []captureFileView `json:"items"`
	Total      int64             `json:"total"`
	NextCursor string            `json:"next_cursor,omitempty"`
}

func registerLogAPIRoutes(mux *http.ServeMux, svc *obslog.Service, live *obslog.LiveHub) {
	mux.HandleFunc("GET /api/requests", func(w http.ResponseWriter, r *http.Request) {
		handleListRecords(svc, live, w, r)
	})
	mux.HandleFunc("GET /api/requests/{key}", func(w http.ResponseWriter, r *http.Request) {
		handleGetRecord(svc, live, w, r)
	})
	mux.HandleFunc("GET /api/files", func(w http.ResponseWriter, r *http.Request) {
		handleListFiles(svc, live, w, r)
	})
	mux.HandleFunc("GET /api/file", func(w http.ResponseWriter, r *http.Request) {
		handleFile(svc, live, w, r)
	})
	mux.HandleFunc("GET /api/tail", func(w http.ResponseWriter, r *http.Request) {
		handleTail(svc, live, w, r)
	})
	mux.HandleFunc("GET /api/events", func(w http.ResponseWriter, r *http.Request) {
		handleEvents(live, w, r)
	})
}

// NewLogHandler serves the loopback-only read-only observability log viewer and optional UI.
func NewLogHandler(svc *obslog.Service, live *obslog.LiveHub, uiHandler http.Handler) http.Handler {
	if uiHandler == nil {
		uiHandler = http.NotFoundHandler()
	}
	mux := http.NewServeMux()
	registerLogAPIRoutes(mux, svc, live)
	mux.HandleFunc("GET /api/capabilities", func(w http.ResponseWriter, r *http.Request) {
		send(w, map[string]bool{"settings": false})
	})
	mux.HandleFunc("GET /api/", http.NotFound)
	mux.Handle("GET /", uiHandler)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.Header().Set("Referrer-Policy", "no-referrer")
		w.Header().Set("Content-Security-Policy", "default-src 'self'; script-src 'self'; style-src 'self'; connect-src 'self'; img-src 'self' data:; frame-ancestors 'none'; base-uri 'none'; form-action 'none'")
		host := r.Host
		if parsed, _, err := net.SplitHostPort(host); err == nil {
			host = parsed
		}
		if !loopback(host) {
			http.Error(w, "Loopback host required", http.StatusForbidden)
			return
		}
		if origin := r.Header.Get("Origin"); origin != "" {
			u, err := url.Parse(origin)
			if err != nil || u.Host != r.Host || (u.Scheme != "http" && u.Scheme != "https") {
				http.Error(w, "Cross-origin access denied", http.StatusForbidden)
				return
			}
		}
		if r.Method != http.MethodGet && r.Method != http.MethodHead {
			w.Header().Set("Allow", "GET, HEAD")
			http.Error(w, "Read-only viewer", http.StatusMethodNotAllowed)
			return
		}
		if r.Method == http.MethodHead && (r.URL.Path == "/api/tail" || r.URL.Path == "/api/events") {
			w.Header().Set("Content-Type", "text/event-stream")
			return
		}
		mux.ServeHTTP(w, r)
	})
}

func page(r *http.Request) (int, int, error) {
	limit, offset := 100, 0
	var err error
	if value := r.URL.Query().Get("limit"); value != "" {
		limit, err = strconv.Atoi(value)
		if err != nil {
			return 0, 0, err
		}
	}
	if value := r.URL.Query().Get("offset"); value != "" {
		offset, err = strconv.Atoi(value)
		if err != nil {
			return 0, 0, err
		}
	}
	if limit < 1 || limit > 500 || offset < 0 {
		return 0, 0, fmt.Errorf("invalid pagination")
	}
	return limit, offset, nil
}

func offsetValue(r *http.Request) (int64, error) {
	value := r.URL.Query().Get("offset")
	if id := r.Header.Get("Last-Event-ID"); id != "" {
		value = id
	}
	if value == "" {
		return 0, nil
	}
	offset, err := strconv.ParseInt(value, 10, 64)
	if err != nil || offset < 0 {
		return 0, fmt.Errorf("invalid byte offset")
	}
	return offset, nil
}

func indexQueryError(w http.ResponseWriter, err error) {
	if errors.Is(err, context.DeadlineExceeded) {
		http.Error(w, "query timed out; narrow your search range", http.StatusServiceUnavailable)
		return
	}
	http.Error(w, "log query failed: "+err.Error(), http.StatusInternalServerError)
}

func parseHoursWindow(raw string, now time.Time) (sinceMs int64, bucketMs int64, bucketCount int, err error) {
	raw = strings.TrimSpace(strings.ToLower(raw))
	if raw == "" || raw == "24" || raw == "24h" {
		return now.Add(-24 * time.Hour).UnixMilli(), int64((30 * time.Minute) / time.Millisecond), 48, nil
	}
	switch raw {
	case "1", "1h":
		return now.Add(-1 * time.Hour).UnixMilli(), int64((2 * time.Minute) / time.Millisecond), 30, nil
	case "6", "6h":
		return now.Add(-6 * time.Hour).UnixMilli(), int64((10 * time.Minute) / time.Millisecond), 36, nil
	case "168", "7d":
		return now.Add(-7 * 24 * time.Hour).UnixMilli(), int64((4 * time.Hour) / time.Millisecond), 42, nil
	case "720", "30d":
		return now.Add(-30 * 24 * time.Hour).UnixMilli(), int64((12 * time.Hour) / time.Millisecond), 60, nil
	}
	h, pErr := strconv.Atoi(raw)
	if pErr != nil || h <= 0 || h > 24*90 {
		return 0, 0, 0, fmt.Errorf("invalid hours window %q", raw)
	}
	dur := time.Duration(h) * time.Hour
	bMs := max(int64(time.Minute/time.Millisecond), int64((dur/48)/time.Millisecond))
	return now.Add(-dur).UnixMilli(), bMs, 48, nil
}

func buildHistogram(sinceMs, bucketMs int64, bucketCount int, rows []obslog.HistogramBucket, live []obslog.LiveSnapshot) requestHistogramView {
	if bucketMs <= 0 {
		bucketMs = int64((30 * time.Minute) / time.Millisecond)
	}
	startBucket := (sinceMs / bucketMs) * bucketMs
	counts := make(map[int64]int64, len(rows))
	var total int64
	for _, r := range rows {
		counts[r.StartedMs] += r.Count
		total += r.Count
	}
	for _, s := range live {
		ts := s.StartedAt.UTC().UnixMilli()
		if ts >= sinceMs {
			b := (ts / bucketMs) * bucketMs
			counts[b]++
			total++
		}
	}
	buckets := make([]histogramBucketView, 0, bucketCount)
	for i := range bucketCount {
		bStart := startBucket + int64(i)*bucketMs
		buckets = append(buckets, histogramBucketView{
			Started: time.UnixMilli(bStart).UTC().Format(time.RFC3339),
			Count:   counts[bStart],
		})
	}
	return requestHistogramView{
		Buckets:         buckets,
		IntervalSeconds: bucketMs / 1000,
		Total:           total,
	}
}

func handleListRecords(svc *obslog.Service, live *obslog.LiveHub, w http.ResponseWriter, r *http.Request) {
	limit, offset, err := page(r)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	cursor, err := obslog.ParseCursor(r.URL.Query().Get("cursor"))
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	if r.URL.Query().Get("cursor") != "" {
		offset = 0
	}
	now := time.Now().UTC()
	sinceMs, bucketMs, bucketCount, err := parseHoursWindow(r.URL.Query().Get("hours"), now)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}

	stateFilter := strings.TrimSpace(strings.ToLower(r.URL.Query().Get("state")))
	methodFilter := strings.ToUpper(strings.TrimSpace(r.URL.Query().Get("method")))
	search := strings.TrimSpace(r.URL.Query().Get("q"))

	activeAll := live.Active()
	matchedLive := filterLiveSnapshots(activeAll, sinceMs, stateFilter, methodFilter, search)

	var dbState string
	switch stateFilter {
	case "errors", "failed":
		dbState = "errors"
	case "completed":
		dbState = "completed"
	case "unfinished", "in_progress":
		// Unfinished records only exist in LiveHub.
		items := make([]transactionView, 0, len(matchedLive))
		for _, s := range matchedLive {
			items = append(items, liveToTransaction(s, now))
		}
		if offset > len(items) {
			items = []transactionView{}
		} else {
			end := min(len(items), offset+limit)
			items = items[offset:end]
		}
		ctx, cancel := context.WithTimeout(r.Context(), 2*time.Second)
		defer cancel()
		statsPage, _ := svc.QueryPage(ctx, obslog.PageQuery{Limit: 1})
		send(w, requestPageView{
			Histogram:  buildHistogram(sinceMs, bucketMs, bucketCount, nil, matchedLive),
			Items:      items,
			Total:      int64(len(matchedLive)),
			All:        statsPage.All + int64(len(activeAll)),
			Unfinished: int64(len(activeAll)),
			Errors:     statsPage.Errors,
		})
		return
	}

	ctx, cancel := context.WithTimeout(r.Context(), 2*time.Second)
	defer cancel()
	pageRes, err := svc.QueryPage(ctx, obslog.PageQuery{
		SinceMs:  sinceMs,
		State:    dbState,
		Method:   methodFilter,
		Search:   search,
		Cursor:   cursor,
		Limit:    limit,
		Offset:   offset,
		BucketMs: bucketMs,
	})
	if err != nil {
		indexQueryError(w, err)
		return
	}

	items := make([]transactionView, 0, len(matchedLive)+len(pageRes.Items))
	if offset == 0 && cursor.StartedAt == 0 {
		for _, s := range matchedLive {
			items = append(items, liveToTransaction(s, now))
		}
	}
	for _, it := range pageRes.Items {
		if len(items) >= limit {
			break
		}
		items = append(items, pageItemToTransaction(it))
	}

	send(w, requestPageView{
		Histogram:  buildHistogram(sinceMs, bucketMs, bucketCount, pageRes.Buckets, matchedLive),
		Items:      items,
		Total:      pageRes.Total + int64(len(matchedLive)),
		All:        pageRes.All + int64(len(activeAll)),
		Unfinished: int64(len(activeAll)),
		Errors:     pageRes.Errors,
		NextCursor: pageRes.NextCursor,
	})
}

func handleGetRecord(svc *obslog.Service, live *obslog.LiveHub, w http.ResponseWriter, r *http.Request) {
	key := r.PathValue("key")
	if sess, ok := live.Get(key); ok {
		send(w, liveToTransaction(sess.Snapshot(), time.Now().UTC()))
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 2*time.Second)
	defer cancel()
	detail, err := svc.GetDetail(ctx, key)
	if errors.Is(err, obslog.ErrNotFound) {
		http.NotFound(w, r)
		return
	}
	if err != nil {
		indexQueryError(w, err)
		return
	}
	send(w, detailToTransaction(detail))
}

func handleListFiles(svc *obslog.Service, live *obslog.LiveHub, w http.ResponseWriter, r *http.Request) {
	limit, offset, err := page(r)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	cursor, err := obslog.ParseCursor(r.URL.Query().Get("cursor"))
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	if r.URL.Query().Get("cursor") != "" {
		offset = 0
	}
	search := strings.TrimSpace(r.URL.Query().Get("q"))
	ctx, cancel := context.WithTimeout(r.Context(), 2*time.Second)
	defer cancel()
	pageRes, err := svc.QueryPage(ctx, obslog.PageQuery{
		Search: search,
		Cursor: cursor,
		Limit:  max(1, limit/2),
		Offset: offset / 2,
	})
	if err != nil {
		indexQueryError(w, err)
		return
	}
	items := make([]captureFileView, 0, len(pageRes.Items)*2)
	for _, it := range pageRes.Items {
		mod := time.UnixMilli(it.CompletedAt).UTC().Format(time.RFC3339)
		items = append(items,
			captureFileView{Name: it.RequestID + ".req.bin", Size: it.RequestBytes, Modified: mod},
			captureFileView{Name: it.RequestID + ".resp.bin", Size: it.ResponseBytes, Modified: mod},
		)
	}
	send(w, filePageView{
		Items:      items,
		Total:      pageRes.Total * 2,
		NextCursor: pageRes.NextCursor,
	})
}

func parseVirtualStreamName(name string) (requestID, kind string, ok bool) {
	if strings.HasSuffix(name, ".req.bin") {
		id := strings.TrimSuffix(name, ".req.bin")
		return id, "req", id != ""
	}
	if strings.HasSuffix(name, ".resp.bin") {
		id := strings.TrimSuffix(name, ".resp.bin")
		return id, "resp", id != ""
	}
	return "", "", false
}

func loadPersistedWire(ctx context.Context, svc *obslog.Service, requestID, kind string) ([]byte, time.Time, error) {
	detail, err := svc.GetDetail(ctx, requestID)
	if err != nil {
		return nil, time.Time{}, err
	}
	mod := time.UnixMilli(detail.CompletedAt).UTC()
	if kind == "req" {
		return obslog.FormatRequestWire(detail.RequestMeta, detail.Payload), mod, nil
	}
	return obslog.FormatResponseWire(detail.RequestMeta, detail.Payload), mod, nil
}

func handleFile(svc *obslog.Service, live *obslog.LiveHub, w http.ResponseWriter, r *http.Request) {
	name := r.URL.Query().Get("name")
	reqID, kind, ok := parseVirtualStreamName(name)
	if !ok {
		http.NotFound(w, r)
		return
	}

	var raw []byte
	modTime := time.Now().UTC()
	if sess, found := live.Get(reqID); found {
		raw = sess.Bytes(kind)
	} else {
		ctx, cancel := context.WithTimeout(r.Context(), 5*time.Second)
		defer cancel()
		var err error
		raw, modTime, err = loadPersistedWire(ctx, svc, reqID, kind)
		if errors.Is(err, obslog.ErrNotFound) {
			http.NotFound(w, r)
			return
		}
		if err != nil {
			indexQueryError(w, err)
			return
		}
	}

	if r.URL.Query().Get("download") == "1" {
		w.Header().Set("Content-Type", "application/octet-stream")
		w.Header().Set("Content-Disposition", fmt.Sprintf("attachment; filename=%q", name))
		http.ServeContent(w, r, name, modTime, bytes.NewReader(raw))
		return
	}
	offset, err := offsetValue(r)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	size := int64(len(raw))
	if offset > size {
		http.Error(w, "Offset exceeds current capture size", http.StatusRequestedRangeNotSatisfiable)
		return
	}
	end := min(size, offset+64<<10)
	chunk := raw[offset:end]
	send(w, map[string]any{
		"data":   base64.StdEncoding.EncodeToString(chunk),
		"offset": offset,
		"next":   end,
		"size":   size,
	})
}

func eventStream(w http.ResponseWriter) (*http.ResponseController, error) {
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("X-Accel-Buffering", "no")
	controller := http.NewResponseController(w)
	return controller, controller.Flush()
}

func sendEvent(w http.ResponseWriter, controller *http.ResponseController, kind, id string, value any) error {
	_ = controller.SetWriteDeadline(time.Now().Add(15 * time.Second))
	data, err := json.Marshal(value)
	if err != nil {
		return err
	}
	if id != "" {
		if _, err = fmt.Fprintf(w, "id: %s\n", id); err != nil {
			return err
		}
	}
	if _, err = fmt.Fprintf(w, "event: %s\ndata: %s\n\n", kind, data); err != nil {
		return err
	}
	err = controller.Flush()
	_ = controller.SetWriteDeadline(time.Time{})
	return err
}

func handleEvents(live *obslog.LiveHub, w http.ResponseWriter, r *http.Request) {
	controller, err := eventStream(w)
	if err != nil {
		return
	}
	heartbeat := time.NewTicker(15 * time.Second)
	defer heartbeat.Stop()
	if live == nil {
		if err := sendEvent(w, controller, "change", "", map[string]any{"revision": 0, "problem": ""}); err != nil {
			return
		}
		for {
			select {
			case <-r.Context().Done():
				return
			case <-heartbeat.C:
				if err := sendEvent(w, controller, "change", "", map[string]any{"revision": 0, "problem": ""}); err != nil {
					return
				}
			}
		}
	}
	for {
		revision, wake := live.SubscribeChanges()
		if err := sendEvent(w, controller, "change", "", map[string]any{"revision": revision, "problem": ""}); err != nil {
			return
		}
		select {
		case <-r.Context().Done():
			return
		case <-wake:
		case <-heartbeat.C:
		}
	}
}

func handleTail(svc *obslog.Service, live *obslog.LiveHub, w http.ResponseWriter, r *http.Request) {
	name := r.URL.Query().Get("name")
	if !strings.HasSuffix(name, ".bin") {
		http.Error(w, "Only capture streams can be followed", http.StatusBadRequest)
		return
	}
	reqID, kind, ok := parseVirtualStreamName(name)
	if !ok {
		http.NotFound(w, r)
		return
	}
	offset, err := offsetValue(r)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}

	// Fast path: stream live in-memory chunks with zero polling via LiveSession waitCh.
	if sess, found := live.Get(reqID); found {
		buf := make([]byte, 64<<10)
		_, size, _, _ := sess.ReadAt(kind, 0, nil)
		if offset > size {
			http.Error(w, "Offset exceeds current capture size", http.StatusRequestedRangeNotSatisfiable)
			return
		}
		controller, err := eventStream(w)
		if err != nil {
			return
		}
		heartbeat := time.NewTicker(15 * time.Second)
		defer heartbeat.Stop()
		for {
			if r.Context().Err() != nil {
				return
			}
			n, _, finished, waitCh := sess.ReadAt(kind, offset, buf)
			if n > 0 {
				next := offset + int64(n)
				if sendEvent(w, controller, "chunk", strconv.FormatInt(next, 10), map[string]any{
					"offset": offset,
					"next":   next,
					"data":   base64.StdEncoding.EncodeToString(buf[:n]),
				}) != nil {
					return
				}
				offset = next
				continue
			}
			if finished {
				_ = sendEvent(w, controller, "end", strconv.FormatInt(offset, 10), map[string]any{"offset": offset})
				return
			}
			select {
			case <-r.Context().Done():
				return
			case <-waitCh:
			case <-heartbeat.C:
				if sendEvent(w, controller, "waiting", "", map[string]any{"offset": offset}) != nil {
					return
				}
			}
		}
	}

	// Persisted path: load from SQLite or archive ObjectStore, stream chunks, emit end.
	ctx, cancel := context.WithTimeout(r.Context(), 5*time.Second)
	raw, _, err := loadPersistedWire(ctx, svc, reqID, kind)
	cancel()
	if errors.Is(err, obslog.ErrNotFound) {
		http.NotFound(w, r)
		return
	}
	if err != nil {
		indexQueryError(w, err)
		return
	}
	size := int64(len(raw))
	if offset > size {
		http.Error(w, "Offset exceeds current capture size", http.StatusRequestedRangeNotSatisfiable)
		return
	}
	controller, err := eventStream(w)
	if err != nil {
		return
	}
	for offset < size {
		if r.Context().Err() != nil {
			return
		}
		end := min(size, offset+64<<10)
		if sendEvent(w, controller, "chunk", strconv.FormatInt(end, 10), map[string]any{
			"offset": offset,
			"next":   end,
			"data":   base64.StdEncoding.EncodeToString(raw[offset:end]),
		}) != nil {
			return
		}
		offset = end
	}
	_ = sendEvent(w, controller, "end", strconv.FormatInt(offset, 10), map[string]any{"offset": offset})
}

// --- View mapping helpers ---

func filterLiveSnapshots(in []obslog.LiveSnapshot, sinceMs int64, state, method, search string) []obslog.LiveSnapshot {
	if len(in) == 0 {
		return nil
	}
	if state == "errors" || state == "failed" || state == "completed" {
		return nil
	}
	q := strings.ToLower(search)
	out := make([]obslog.LiveSnapshot, 0, len(in))
	for _, s := range in {
		if sinceMs > 0 && s.StartedAt.UTC().UnixMilli() < sinceMs {
			continue
		}
		if method != "" && !strings.EqualFold(s.Method, method) {
			continue
		}
		if q != "" {
			haystack := strings.ToLower(s.Model + " " + s.Path + " " + s.ChannelName + " " + s.RequestID)
			if !strings.Contains(haystack, q) {
				continue
			}
		}
		out = append(out, s)
	}
	return out
}

func liveToTransaction(s obslog.LiveSnapshot, now time.Time) transactionView {
	dur := max(int64(0), now.Sub(s.StartedAt).Milliseconds())
	provider := s.ChannelName
	if provider == "" {
		provider = s.ChannelID
	}
	return transactionView{
		Key: s.RequestID,
		Metadata: logMetadataView{
			ID:             s.RequestID,
			Provider:       provider,
			UserAgent:      s.UserAgent,
			Method:         s.Method,
			TargetURL:      s.Path,
			SourceURL:      s.SourceURL,
			ResponseStatus: s.StatusCode,
			Model:          s.Model,
			PayloadState:   "live",
		},
		Started:       s.StartedAt.UTC().Format(time.RFC3339),
		State:         "in_progress",
		RequestFile:   s.RequestID + ".req.bin",
		ResponseFile:  s.RequestID + ".resp.bin",
		RequestBytes:  s.RequestBytes,
		ResponseBytes: s.ResponseBytes,
		DurationMs:    dur,
	}
}

func pageItemToTransaction(it obslog.PageItem) transactionView {
	return metaToTransaction(it.RequestMeta, it.RequestBytes, it.ResponseBytes, "")
}

func detailToTransaction(d obslog.Detail) transactionView {
	reqWire := obslog.FormatRequestWire(d.RequestMeta, d.Payload)
	respWire := obslog.FormatResponseWire(d.RequestMeta, d.Payload)
	ua := ""
	if d.Payload != nil {
		for k, v := range d.Payload.RequestHeaders {
			if strings.EqualFold(k, "User-Agent") {
				ua = v
				break
			}
		}
	}
	tx := metaToTransaction(d.RequestMeta, int64(len(reqWire)), int64(len(respWire)), ua)
	if d.ArchiveUnavailable {
		tx.Problems = append(tx.Problems, "archived payload unavailable")
	}
	return tx
}

func metaToTransaction(m obslog.RequestMeta, reqBytes, respBytes int64, userAgent string) transactionView {
	state := "completed"
	if m.ErrorMessage != "" || m.StatusCode >= 400 {
		state = "failed"
	}
	provider := m.ChannelName
	if provider == "" {
		provider = m.ChannelID
	}
	meta := logMetadataView{
		ID:             m.RequestID,
		Provider:       provider,
		UserAgent:      userAgent,
		Method:         m.Method,
		TargetURL:      m.Path,
		SourceURL:      m.Path,
		ResponseStatus: m.StatusCode,
		Model:          m.Model,
		PayloadState:   m.PayloadState,
		ArchiveKey:     m.ArchiveKey,
	}
	if m.InputTokens > 0 {
		v := m.InputTokens
		meta.InputTokens = &v
	}
	if m.OutputTokens > 0 {
		v := m.OutputTokens
		meta.OutputTokens = &v
	}
	if m.TTFTMs > 0 {
		v := m.TTFTMs
		meta.TimeToFirstToken = &v
	}
	var problems []string
	if m.ErrorMessage != "" {
		problems = []string{m.ErrorMessage}
	}
	return transactionView{
		Key:           m.RequestID,
		Metadata:      meta,
		Started:       time.UnixMilli(m.StartedAt).UTC().Format(time.RFC3339),
		State:         state,
		RequestFile:   m.RequestID + ".req.bin",
		ResponseFile:  m.RequestID + ".resp.bin",
		RequestBytes:  reqBytes,
		ResponseBytes: respBytes,
		DurationMs:    m.DurationMs,
		Problems:      problems,
	}
}
