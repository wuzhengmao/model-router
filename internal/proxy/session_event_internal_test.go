package proxy

import (
	"bufio"
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"sort"
	"strings"
	"testing"
	"time"

	"model-router/internal/config"
)

// §24.34 M15ht–M15ic: WS events carry the §24.33 session short hash.

// sessionMonitorClient registers a hub client whose send queue this test reads
// directly, so no WebSocket framing is involved.
func sessionMonitorClient(t *testing.T, hub *monitorHub) *monitorClient {
	t.Helper()
	serverConn, peerConn := net.Pipe()
	t.Cleanup(func() {
		_ = serverConn.Close()
		_ = peerConn.Close()
	})
	client := newMonitorClient(hub, serverConn,
		bufio.NewReadWriter(bufio.NewReader(serverConn), bufio.NewWriter(serverConn)))
	hub.add(client)
	t.Cleanup(func() { hub.remove(client) })
	return client
}

// sessionCollectUntil reads queued frames and returns their raw payloads up to
// and including the first frame of the wanted type.
func sessionCollectUntil(t *testing.T, client *monitorClient, want string) []string {
	t.Helper()
	deadline := time.After(2 * time.Second)
	var frames []string
	for {
		select {
		case payload := <-client.send:
			frames = append(frames, string(payload))
			var frame struct {
				Type string `json:"type"`
			}
			if err := json.Unmarshal(payload, &frame); err != nil {
				t.Fatalf("decode frame %q: %v", payload, err)
			}
			if frame.Type == want {
				return frames
			}
		case <-deadline:
			t.Fatalf("timed out waiting for %q frame", want)
		}
	}
}

func sessionDecodeFrame(t *testing.T, raw string) map[string]any {
	t.Helper()
	var frame map[string]any
	if err := json.Unmarshal([]byte(raw), &frame); err != nil {
		t.Fatalf("decode frame %q: %v", raw, err)
	}
	return frame
}

// sessionFrame returns the first frame of the wanted type, discarding earlier
// frames.
func sessionFrame(t *testing.T, client *monitorClient, want string) (map[string]any, string) {
	t.Helper()
	frames := sessionCollectUntil(t, client, want)
	raw := frames[len(frames)-1]
	return sessionDecodeFrame(t, raw), raw
}

func sessionFrameValue(t *testing.T, frame map[string]any, key string) string {
	t.Helper()
	value, ok := frame[key].(string)
	if !ok {
		t.Fatalf("frame has no string %q: %v", key, frame)
	}
	return value
}

func sessionSortedKeys(m map[string]any) []string {
	keys := make([]string, 0, len(m))
	for key := range m {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	return keys
}

func sessionAssertKeys(t *testing.T, name string, got map[string]any, want []string) {
	t.Helper()
	sort.Strings(want)
	keys := sessionSortedKeys(got)
	if len(keys) != len(want) {
		t.Fatalf("%s keys = %v, want %v", name, keys, want)
	}
	for i := range want {
		if keys[i] != want[i] {
			t.Fatalf("%s keys = %v, want %v", name, keys, want)
		}
	}
}

// sessionNewHandler builds a Handler whose hub has one attached monitor client.
func sessionNewHandler(t *testing.T, instances ...config.Instance) (*Handler, *monitorHub, *monitorClient) {
	t.Helper()
	hub := newMonitorHub()
	handler := newCBHandler(t, &cbClock{now: time.Now()}, 3, time.Minute, instances...)
	handler.monitor = hub
	return handler, hub, sessionMonitorClient(t, hub)
}

// TestSessionEventStartFrameCarriesSession covers M15ht and M204: the session
// is fixed before the first start broadcast, so the very first frame already
// carries it, and it matches the route log exactly.
func TestSessionEventStartFrameCarriesSession(t *testing.T) {
	const rawID = "dsh-session/start-frame"
	backend := newCBBackend(t, http.StatusOK)
	handler, _, client := sessionNewHandler(t, cbOpenAIInstance(backend, "only", "gpt-x"))
	server := httptest.NewServer(handler)
	t.Cleanup(server.Close)
	logs := captureStreamLogs(t)

	if status, _ := stickySend(t, server.URL, `{"model":"gpt-x"}`,
		map[string]string{sessionHeader: rawID}); status != http.StatusOK {
		t.Fatalf("status = %d, want 200", status)
	}
	start, raw := sessionFrame(t, client, "start")
	got := sessionFrameValue(t, start, "session")
	if got == "" {
		t.Fatalf("first start frame has an empty session: %s", raw)
	}
	if want := stickyHash(rawID); got != want {
		t.Errorf("start session = %q, want %q", got, want)
	}
	line := stickyRouteLine(t, logs())
	if want := "session=" + got + " src=header"; !strings.Contains(line, want) {
		t.Errorf("route line = %q, want %q", line, want)
	}
}

// TestSessionEventStartFrameMetadataSource covers M200 for the metadata path:
// the event carries whatever requestSession resolved, not a header-only value.
func TestSessionEventStartFrameMetadataSource(t *testing.T) {
	backend := newCBBackend(t, http.StatusOK)
	handler, _, client := sessionNewHandler(t, cbOpenAIInstance(backend, "only", "gpt-x"))
	server := httptest.NewServer(handler)
	t.Cleanup(server.Close)

	body := `{"model":"gpt-x","metadata":{"user_id":"{\"session_id\":\"meta-id\"}"}}`
	if status, _ := stickySend(t, server.URL, body, nil); status != http.StatusOK {
		t.Fatalf("status = %d, want 200", status)
	}
	start, _ := sessionFrame(t, client, "start")
	if got, want := sessionFrameValue(t, start, "session"), stickyHash("meta-id"); got != want {
		t.Errorf("metadata session = %q, want %q", got, want)
	}
}

// TestSessionEventOmitsSessionWhenNone covers M15hu/M203: without an identifier
// the field is absent from the JSON rather than an empty string.
func TestSessionEventOmitsSessionWhenNone(t *testing.T) {
	backend := newCBBackend(t, http.StatusOK)
	handler, _, client := sessionNewHandler(t, cbOpenAIInstance(backend, "only", "gpt-x"))
	server := httptest.NewServer(handler)
	t.Cleanup(server.Close)
	logs := captureStreamLogs(t)

	if status, _ := stickySend(t, server.URL, `{"model":"gpt-x"}`, nil); status != http.StatusOK {
		t.Fatalf("status = %d, want 200", status)
	}
	start, raw := sessionFrame(t, client, "start")
	if _, ok := start["session"]; ok {
		t.Errorf("start frame gained a session without an identifier: %s", raw)
	}
	if strings.Contains(raw, `"session"`) {
		t.Errorf("start frame JSON contains a session key: %s", raw)
	}
	if strings.Contains(logs(), "route session=") {
		t.Errorf("route session log printed without an identifier:\n%s", logs())
	}
}

// TestSessionEventRetryFrameMatchesStart covers M15hv/M201.
func TestSessionEventRetryFrameMatchesStart(t *testing.T) {
	front := newCBBackend(t, http.StatusInternalServerError)
	back := newCBBackend(t, http.StatusOK)
	handler, _, client := sessionNewHandler(t,
		cbOpenAIInstance(front, "front", "gpt-x"),
		cbOpenAIInstance(back, "back", "gpt-x"),
	)
	server := httptest.NewServer(handler)
	t.Cleanup(server.Close)

	if status, _ := stickySend(t, server.URL, `{"model":"gpt-x"}`,
		map[string]string{sessionHeader: "retry-session"}); status != http.StatusOK {
		t.Fatalf("status = %d, want 200", status)
	}
	start, _ := sessionFrame(t, client, "start")
	retry, retryRaw := sessionFrame(t, client, "retry")
	startSession := sessionFrameValue(t, start, "session")
	if startSession == "" {
		t.Fatalf("start frame has no session: %v", start)
	}
	if got := sessionFrameValue(t, retry, "session"); got != startSession {
		t.Errorf("retry session = %q, want %q (start)", got, startSession)
	}
	if !strings.Contains(retryRaw, `"session"`) {
		t.Errorf("retry frame JSON has no session key: %s", retryRaw)
	}
	if reason := sessionFrameValue(t, retry, "reason"); reason != retryReasonUpstreamStatus {
		t.Errorf("retry reason = %q, want %q", reason, retryReasonUpstreamStatus)
	}
}

// TestSessionEventEndSnapshotMatchesStart covers M15hw: the ended ring row and
// the end frame stay consistent with the start frame (and the end frame keeps
// its pre-§24.34 shape).
func TestSessionEventEndSnapshotMatchesStart(t *testing.T) {
	backend := newCBBackend(t, http.StatusOK)
	handler, hub, client := sessionNewHandler(t, cbOpenAIInstance(backend, "only", "gpt-x"))
	server := httptest.NewServer(handler)
	t.Cleanup(server.Close)

	if status, _ := stickySend(t, server.URL, `{"model":"gpt-x"}`,
		map[string]string{sessionHeader: "end-session"}); status != http.StatusOK {
		t.Fatalf("status = %d, want 200", status)
	}
	start, _ := sessionFrame(t, client, "start")
	end, endRaw := sessionFrame(t, client, "end")
	if _, ok := end["session"]; ok {
		t.Errorf("end frame gained a session field: %s", endRaw)
	}

	want := sessionFrameValue(t, start, "session")
	id := sessionFrameValue(t, start, "id")
	rows := hub.stats.recentRequests()
	if len(rows) != 1 {
		t.Fatalf("recent requests = %d, want 1", len(rows))
	}
	if rows[0].ID != id {
		t.Fatalf("recent request id = %q, want %q", rows[0].ID, id)
	}
	if rows[0].Session != want {
		t.Errorf("ended snapshot session = %q, want %q", rows[0].Session, want)
	}
}

// TestSessionEventSnapshotFrameCarriesSession covers M15hx for both an
// in-progress row and a replayed history row, using the exact payload a new
// connection receives.
func TestSessionEventSnapshotFrameCarriesSession(t *testing.T) {
	hub := newMonitorHub()
	sessionMonitorClient(t, hub)
	want := stickyHash("snapshot-session")
	req := httptest.NewRequest(http.MethodPost, PathOpenAI, nil)
	tracker := hub.trackRequest(req, protocolOpenAI, "gpt-x", want)
	tracker.begin(&candidate{inst: &instanceRuntime{name: "only"}, model: "gpt-x"})

	snapshot := sessionDecodeFrame(t, string(hub.snapshotPayload(1)))
	requests, ok := snapshot["requests"].([]any)
	if !ok || len(requests) != 1 {
		t.Fatalf("snapshot requests = %v, want one in-progress row", snapshot["requests"])
	}
	inProgress, ok := requests[0].(map[string]any)
	if !ok {
		t.Fatalf("snapshot row is not an object: %v", requests[0])
	}
	if got := sessionFrameValue(t, inProgress, "session"); got != want {
		t.Errorf("in-progress snapshot session = %q, want %q", got, want)
	}
	if ended, _ := inProgress["ended"].(bool); ended {
		t.Errorf("in-progress snapshot row reports ended: %v", inProgress)
	}

	tracker.end(http.StatusOK, nil, attemptMetrics{})

	snapshot = sessionDecodeFrame(t, string(hub.snapshotPayload(1)))
	requests, ok = snapshot["requests"].([]any)
	if !ok || len(requests) != 1 {
		t.Fatalf("snapshot requests = %v, want one ended row", snapshot["requests"])
	}
	history, ok := requests[0].(map[string]any)
	if !ok {
		t.Fatalf("snapshot row is not an object: %v", requests[0])
	}
	if got := sessionFrameValue(t, history, "session"); got != want {
		t.Errorf("history snapshot session = %q, want %q", got, want)
	}
	if ended, _ := history["ended"].(bool); !ended {
		t.Errorf("history snapshot row does not report ended: %v", history)
	}
}

// TestSessionEventDistinctAndStable covers M15ia: two identifiers map to
// different sessions, the same identifier always maps to the same session.
func TestSessionEventDistinctAndStable(t *testing.T) {
	backend := newCBBackend(t, http.StatusOK)
	handler, _, client := sessionNewHandler(t, cbOpenAIInstance(backend, "only", "gpt-x"))
	server := httptest.NewServer(handler)
	t.Cleanup(server.Close)

	sessions := make(map[string]string)
	for _, rawID := range []string{"session-a", "session-b", "session-a"} {
		if status, _ := stickySend(t, server.URL, `{"model":"gpt-x"}`,
			map[string]string{sessionHeader: rawID}); status != http.StatusOK {
			t.Fatalf("status = %d, want 200", status)
		}
		start, _ := sessionFrame(t, client, "start")
		sessions[rawID] = sessionFrameValue(t, start, "session")
	}
	a, b := sessions["session-a"], sessions["session-b"]
	if a == "" || b == "" {
		t.Fatalf("empty session values: a=%q b=%q", a, b)
	}
	if a == b {
		t.Errorf("two identifiers produced the same session %q", a)
	}
	if len(a) != 8 || strings.ToLower(a) != a || strings.Trim(a, "0123456789abcdef") != "" {
		t.Errorf("session %q is not 8 lowercase hex characters", a)
	}
	if len(b) != 8 || strings.ToLower(b) != b || strings.Trim(b, "0123456789abcdef") != "" {
		t.Errorf("session %q is not 8 lowercase hex characters", b)
	}
}

// TestSessionEventNoRawIdentifier covers M15ib/M206: only the short hash leaves
// the process; the raw identifier never appears in any event JSON.
func TestSessionEventNoRawIdentifier(t *testing.T) {
	const rawID = "raw-session-id-3F9A7C1E"
	backend := newCBBackend(t, http.StatusOK)
	handler, hub, client := sessionNewHandler(t, cbOpenAIInstance(backend, "only", "gpt-x"))
	server := httptest.NewServer(handler)
	t.Cleanup(server.Close)

	if status, _ := stickySend(t, server.URL, `{"model":"gpt-x"}`,
		map[string]string{sessionHeader: rawID}); status != http.StatusOK {
		t.Fatalf("status = %d, want 200", status)
	}
	frames := sessionCollectUntil(t, client, "end")
	frames = append(frames, string(hub.snapshotPayload(1)), string(hub.statsPayload(1)))
	hash := stickyHash(rawID)
	found := false
	for _, raw := range frames {
		if strings.Contains(raw, rawID) {
			t.Errorf("event JSON leaked the raw session id: %s", raw)
		}
		if strings.Contains(raw, hash) {
			found = true
		}
	}
	if !found {
		t.Errorf("no event carried the expected session hash %q", hash)
	}
}

// TestSessionEventStatsShapeUnchanged covers M15hy/M15ic/M209: stats, chunk and
// end frames keep their pre-§24.34 shape, and /api/stats gains no session field.
func TestSessionEventStatsShapeUnchanged(t *testing.T) {
	backend := newCBBackend(t, http.StatusInternalServerError)
	handler, hub, client := sessionNewHandler(t, cbOpenAIInstance(backend, "only", "gpt-x"))
	server := httptest.NewServer(handler)
	t.Cleanup(server.Close)

	if status, _ := stickySend(t, server.URL, `{"model":"gpt-x"}`,
		map[string]string{sessionHeader: "stats-session"}); status != http.StatusInternalServerError {
		t.Fatalf("status = %d, want 500", status)
	}
	frames := sessionCollectUntil(t, client, "end")
	frames = append(frames, string(hub.statsPayload(1)))

	for _, raw := range frames {
		frame := sessionDecodeFrame(t, raw)
		switch frame["type"] {
		case "chunk":
			sessionAssertKeys(t, "chunk frame", frame, []string{
				"type", "id", "seq", "tsStart", "tsEnd", "bytes",
				"deltaTokens", "contentDeltas", "cumTokens", "tokensKnown",
			})
		case "end":
			// This request failed, so the pre-existing optional fields are
			// present; the point is that no session field joined them.
			sessionAssertKeys(t, "end frame", frame, []string{
				"type", "id", "status", "durationMs", "inTokens", "outTokens",
				"chunks", "ttftMs", "genMs", "tps", "instName", "upstreamModel",
				"error", "upstreamBody", "reqShape",
			})
		case "stats":
			sessionAssertKeys(t, "stats frame", frame, []string{"type", "ts", "data"})
			data, ok := frame["data"].(map[string]any)
			if !ok {
				t.Fatalf("stats frame data is not an object: %s", raw)
			}
			if _, ok := data["session"]; ok {
				t.Errorf("stats frame data gained a session field: %s", raw)
			}
		}
	}

	// /api/stats encodes exactly this struct (stats.go serveStats).
	data, err := json.Marshal(hub.snapshotStats(1))
	if err != nil {
		t.Fatalf("marshal stats: %v", err)
	}
	var stats map[string]any
	if err := json.Unmarshal(data, &stats); err != nil {
		t.Fatalf("unmarshal stats: %v", err)
	}
	sessionAssertKeys(t, "stats", stats, []string{
		"uptime", "version", "wsClients", "activeRequests", "qps", "requests",
		"byProtocol", "ttft", "duration", "inTokens", "outTokens", "avgTps",
		"retries", "instances", "recentErrors",
	})
	if _, ok := stats["session"]; ok {
		t.Errorf("stats top level gained a session field: %s", data)
	}
	recent, ok := stats["recentErrors"].([]any)
	if !ok || len(recent) != 1 {
		t.Fatalf("recentErrors = %v, want one entry", stats["recentErrors"])
	}
	entry, ok := recent[0].(map[string]any)
	if !ok {
		t.Fatalf("recentErrors entry is not an object: %v", recent[0])
	}
	allowed := map[string]bool{
		"ts": true, "status": true, "instName": true, "upstreamModel": true,
		"model": true, "error": true, "upstreamBody": true, "reqShape": true,
	}
	for key := range entry {
		if key == "session" {
			t.Errorf("recentErrors entry gained a session field: %v", entry)
		}
		if !allowed[key] {
			t.Errorf("recentErrors entry gained unexpected key %q: %v", key, entry)
		}
	}
	for _, key := range []string{"ts", "status", "instName", "upstreamModel", "model", "error"} {
		if _, ok := entry[key]; !ok {
			t.Errorf("recentErrors entry lost key %q: %v", key, entry)
		}
	}
	if strings.Contains(string(data), `"session"`) {
		t.Errorf("stats JSON mentions session: %s", data)
	}
}

// TestSessionEventForwardedBodyUnchanged covers M15hz/M208: the session event
// field does not touch the bytes sent upstream.
func TestSessionEventForwardedBodyUnchanged(t *testing.T) {
	backend := newCBBackend(t, http.StatusOK)
	handler, _, _ := sessionNewHandler(t, cbOpenAIInstance(backend, "only", "gpt-x"))
	server := httptest.NewServer(handler)
	t.Cleanup(server.Close)

	const body = `{"model":"gpt-x","messages":[{"role":"user","content":"hello"}],"stream":false}`
	if status, _ := stickySend(t, server.URL, body,
		map[string]string{sessionHeader: "forward-session"}); status != http.StatusOK {
		t.Fatalf("status = %d, want 200", status)
	}
	if got := backend.last().body; got != body {
		t.Errorf("forwarded body = %q, want %q", got, body)
	}
	if got := backend.calls(); got != 1 {
		t.Errorf("upstream calls = %d, want 1", got)
	}
}
