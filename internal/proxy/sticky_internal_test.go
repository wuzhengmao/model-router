package proxy

import (
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"model-router/internal/config"
)

// §24.33 M15hb–M15hq: session affinity and upstream cache observation.

func stickyHash(id string) string {
	sum := sha256.Sum256([]byte(id))
	return fmt.Sprintf("%x", sum[:4])
}

func stickyInstance(backend *cbBackend, name string, sticky bool) config.Instance {
	inst := cbOpenAIInstance(backend, name, "gpt-x")
	inst.Sticky = sticky
	return inst
}

func stickySend(t *testing.T, serverURL, body string, headers map[string]string) (int, string) {
	t.Helper()
	req, err := http.NewRequest(http.MethodPost, serverURL+PathOpenAI, strings.NewReader(body))
	if err != nil {
		t.Fatalf("build request: %v", err)
	}
	req.Header.Set("Authorization", "Bearer tok")
	for name, value := range headers {
		req.Header.Set(name, value)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("send request: %v", err)
	}
	defer resp.Body.Close()
	data, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, string(data)
}

func stickyLogLine(t *testing.T, logs, needle string) string {
	t.Helper()
	line := ""
	for _, candidate := range strings.Split(logs, "\n") {
		if strings.Contains(candidate, needle) {
			line = candidate
		}
	}
	if line == "" {
		t.Fatalf("no log line containing %q in:\n%s", needle, logs)
	}
	return line
}

func stickyRouteLine(t *testing.T, logs string) string {
	t.Helper()
	return stickyLogLine(t, logs, "route session=")
}

func stickyFailN(handler *Handler, proto protocol, index, times int) {
	for i := 0; i < times; i++ {
		handler.recordFailure(handler.byProtocol[proto][index])
	}
}

func stickySetExhausted(inst *instanceRuntime, exhausted bool) {
	inst.mu.Lock()
	inst.quotaExhausted = exhausted
	inst.mu.Unlock()
}

// M15hb: instances without sticky=true never take part. The first request still
// fails over in chain order; the second logs a memory hit as sticky=off and
// keeps the configured order.
func TestStickyDisabledByConfig(t *testing.T) {
	clock := &cbClock{now: time.Date(2026, 11, 21, 10, 0, 0, 0, time.UTC)}
	front := newCBBackend(t, http.StatusInternalServerError)
	back := newCBBackend(t, http.StatusOK)
	handler := newCBHandler(t, clock, 3, time.Minute,
		stickyInstance(front, "front", false),
		stickyInstance(back, "back", false),
	)
	server := httptest.NewServer(handler)
	t.Cleanup(server.Close)
	logs := captureStreamLogs(t)
	headers := map[string]string{sessionHeader: "non-sticky-session"}

	if status, _ := stickySend(t, server.URL, `{"model":"gpt-x"}`, headers); status != http.StatusOK {
		t.Fatalf("first status = %d, want 200", status)
	}
	line := stickyRouteLine(t, logs())
	if want := "sticky=miss pin=none order=front,back"; !strings.Contains(line, want) {
		t.Errorf("first route line = %q, want %q", line, want)
	}

	front.setStatus(http.StatusOK)
	if status, _ := stickySend(t, server.URL, `{"model":"gpt-x"}`, headers); status != http.StatusOK {
		t.Fatalf("second status = %d, want 200", status)
	}
	line = stickyRouteLine(t, logs())
	if want := "sticky=off pin=none order=front,back"; !strings.Contains(line, want) {
		t.Errorf("second route line = %q, want %q", line, want)
	}
	if got := front.calls(); got != 2 {
		t.Errorf("front calls = %d, want 2 (no promotion)", got)
	}
}

// M15hc: the dsh header supplies the session id and is hashed to 8 hex chars.
func TestStickySessionFromHeader(t *testing.T) {
	backend := newCBBackend(t, http.StatusOK)
	handler := newCBHandler(t, &cbClock{now: time.Now()}, 3, time.Minute,
		stickyInstance(backend, "only", false))
	server := httptest.NewServer(handler)
	t.Cleanup(server.Close)
	logs := captureStreamLogs(t)

	stickySend(t, server.URL, `{"model":"gpt-x"}`, map[string]string{sessionHeader: "abc123"})
	line := stickyRouteLine(t, logs())
	if want := "session=" + stickyHash("abc123") + " src=header"; !strings.Contains(line, want) {
		t.Errorf("route line = %q, want %q", line, want)
	}
}

// M15hd: metadata.user_id.session_id is the second source, and the header wins
// when both are present.
func TestStickySessionFromMetadataAndHeaderPriority(t *testing.T) {
	newServer := func(t *testing.T) (*httptest.Server, *Handler) {
		t.Helper()
		backend := newCBBackend(t, http.StatusOK)
		handler := newCBHandler(t, &cbClock{now: time.Now()}, 3, time.Minute,
			stickyInstance(backend, "only", false))
		server := httptest.NewServer(handler)
		t.Cleanup(server.Close)
		return server, handler
	}
	body := fmt.Sprintf(`{"model":"gpt-x","metadata":{"user_id":%q}}`, `{"session_id":"xyz789"}`)

	t.Run("metadata", func(t *testing.T) {
		server, _ := newServer(t)
		logs := captureStreamLogs(t)
		stickySend(t, server.URL, body, nil)
		line := stickyRouteLine(t, logs())
		if want := "session=" + stickyHash("xyz789") + " src=metadata"; !strings.Contains(line, want) {
			t.Errorf("route line = %q, want %q", line, want)
		}
	})

	t.Run("header wins", func(t *testing.T) {
		server, _ := newServer(t)
		logs := captureStreamLogs(t)
		stickySend(t, server.URL, body, map[string]string{sessionHeader: "abc123"})
		line := stickyRouteLine(t, logs())
		if want := "session=" + stickyHash("abc123") + " src=header"; !strings.Contains(line, want) {
			t.Errorf("route line = %q, want %q", line, want)
		}
	})
}

// M15he: without either source there is no route line, no memory write and no
// memory lookup; routing is exactly the 0.1.8 chain order.
func TestStickyNoSessionSkipsMemory(t *testing.T) {
	clock := &cbClock{now: time.Date(2026, 11, 21, 10, 0, 0, 0, time.UTC)}
	front := newCBBackend(t, http.StatusInternalServerError)
	back := newCBBackend(t, http.StatusOK)
	handler := newCBHandler(t, clock, 3, time.Minute,
		stickyInstance(front, "front", true),
		stickyInstance(back, "back", true),
	)
	server := httptest.NewServer(handler)
	t.Cleanup(server.Close)
	logs := captureStreamLogs(t)

	stickySend(t, server.URL, `{"model":"gpt-x"}`, nil)
	stickySend(t, server.URL, `{"model":"gpt-x"}`, nil)
	if strings.Contains(logs(), "route session=") {
		t.Errorf("route line printed without a session:\n%s", logs())
	}
	if got := front.calls(); got != 2 {
		t.Errorf("front calls = %d, want 2 (chain order both times)", got)
	}
	handler.sessions.mu.Lock()
	entries := len(handler.sessions.entries)
	handler.sessions.mu.Unlock()
	if entries != 0 {
		t.Errorf("session memory entries = %d, want 0", entries)
	}
}

// M15hb hardening: an instance without a name cannot be reliably addressed by
// the name-keyed memory, so a success on it must not create an entry. Both
// requests keep the same chain order and stay at sticky=miss.
func TestStickyUnnamedInstanceNotRemembered(t *testing.T) {
	clock := &cbClock{now: time.Date(2026, 11, 21, 10, 0, 0, 0, time.UTC)}
	first := newCBBackend(t, http.StatusOK)
	second := newCBBackend(t, http.StatusOK)
	handler := newCBHandler(t, clock, 3, time.Minute,
		stickyInstance(first, "first", true),
		stickyInstance(second, "second", true),
	)
	// NewWithOptions falls back to base_url for a missing configured name, so
	// the runtime name is the only place an empty name can be exercised.
	for _, inst := range handler.byProtocol[protocolOpenAI] {
		inst.name = ""
	}
	server := httptest.NewServer(handler)
	t.Cleanup(server.Close)
	logs := captureStreamLogs(t)
	headers := map[string]string{sessionHeader: "unnamed"}

	order := ""
	for i := 0; i < 2; i++ {
		if status, _ := stickySend(t, server.URL, `{"model":"gpt-x"}`, headers); status != http.StatusOK {
			t.Fatalf("request %d status = %d, want 200", i+1, status)
		}
		line := stickyRouteLine(t, logs())
		if strings.Contains(line, "sticky=hit:") || !strings.Contains(line, "sticky=miss") {
			t.Fatalf("request %d route line = %q, want sticky=miss", i+1, line)
		}
		got := stickyOrder(t, line)
		if i == 0 {
			order = got
		} else if got != order {
			t.Errorf("order changed between requests: %q -> %q", order, got)
		}
	}
	handler.sessions.mu.Lock()
	entries := len(handler.sessions.entries)
	handler.sessions.mu.Unlock()
	if entries != 0 {
		t.Errorf("session memory entries = %d, want 0", entries)
	}
	if first.calls() != 2 || second.calls() != 0 {
		t.Errorf("calls = first:%d second:%d, want 2/0", first.calls(), second.calls())
	}
}

func stickyOrder(t *testing.T, line string) string {
	t.Helper()
	_, order, ok := strings.Cut(line, "order=")
	if !ok {
		t.Fatalf("route line has no order field: %q", line)
	}
	return order
}

// M15hf: after a success on the sticky instance A, the next request promotes A
// to the front even though it is not the first configured instance.
func TestStickyPromotesRememberedInstance(t *testing.T) {
	clock := &cbClock{now: time.Date(2026, 11, 21, 10, 0, 0, 0, time.UTC)}
	front := newCBBackend(t, http.StatusInternalServerError)
	back := newCBBackend(t, http.StatusOK)
	handler := newCBHandler(t, clock, 3, time.Minute,
		stickyInstance(front, "front", true),
		stickyInstance(back, "back", true),
	)
	server := httptest.NewServer(handler)
	t.Cleanup(server.Close)
	logs := captureStreamLogs(t)
	headers := map[string]string{sessionHeader: "affinity"}

	stickySend(t, server.URL, `{"model":"gpt-x"}`, headers)
	front.setStatus(http.StatusOK)
	if status, _ := stickySend(t, server.URL, `{"model":"gpt-x"}`, headers); status != http.StatusOK {
		t.Fatalf("second status = %d, want 200", status)
	}
	line := stickyRouteLine(t, logs())
	if want := "sticky=hit:back pin=none order=back,front"; !strings.Contains(line, want) {
		t.Errorf("route line = %q, want %q", line, want)
	}
	if got := front.calls(); got != 1 {
		t.Errorf("front calls = %d, want 1 (second request went to back first)", got)
	}
	if got := back.calls(); got != 2 {
		t.Errorf("back calls = %d, want 2", got)
	}
}

// M15hg: an open remembered instance is not promoted, and the miss does not
// erase the memory: once A closes again the same session hits it.
func TestStickyOpenInstanceKeepsMemory(t *testing.T) {
	clock := &cbClock{now: time.Date(2026, 11, 21, 10, 0, 0, 0, time.UTC)}
	front := newCBBackend(t, http.StatusInternalServerError)
	back := newCBBackend(t, http.StatusOK)
	handler := newCBHandler(t, clock, 3, time.Minute,
		stickyInstance(front, "front", true),
		stickyInstance(back, "back", true),
	)
	server := httptest.NewServer(handler)
	t.Cleanup(server.Close)
	logs := captureStreamLogs(t)
	headers := map[string]string{sessionHeader: "recovering"}

	stickySend(t, server.URL, `{"model":"gpt-x"}`, headers)
	stickyFailN(handler, protocolOpenAI, 1, 3)
	if !handler.byProtocol[protocolOpenAI][1].isOpen() {
		t.Fatal("back is not open after three recorded failures")
	}

	front.setStatus(http.StatusInternalServerError)
	back.setStatus(http.StatusInternalServerError)
	stickySend(t, server.URL, `{"model":"gpt-x"}`, headers)
	line := stickyRouteLine(t, logs())
	if want := "sticky=off pin=none order=front"; !strings.Contains(line, want) {
		t.Errorf("route line = %q, want %q", line, want)
	}
	if name, ok := handler.sessions.lookup(sessionKey{proto: protocolOpenAI, session: stickyHash("recovering")}); !ok || name != "back" {
		t.Fatalf("memory after the miss = %q/%v, want back/true", name, ok)
	}

	clock.Advance(2 * time.Minute)
	front.setStatus(http.StatusOK)
	back.setStatus(http.StatusOK)
	if status, _ := stickySend(t, server.URL, `{"model":"gpt-x"}`, headers); status != http.StatusOK {
		t.Fatalf("third status = %d, want 200", status)
	}
	line = stickyRouteLine(t, logs())
	if want := "sticky=hit:back pin=none order=back,front"; !strings.Contains(line, want) {
		t.Errorf("recovered route line = %q, want %q", line, want)
	}
}

// M15hh: an exhausted instance is not promoted; while the protocol is locked the
// pinned instance keeps the first position and sticky stays off.
func TestStickyExhaustedAndLockedNotPromoted(t *testing.T) {
	newHandler := func(t *testing.T) (*Handler, *httptest.Server, *cbBackend, *cbBackend) {
		t.Helper()
		clock := &cbClock{now: time.Date(2026, 11, 21, 10, 0, 0, 0, time.UTC)}
		front := newCBBackend(t, http.StatusInternalServerError)
		back := newCBBackend(t, http.StatusOK)
		handler := newCBHandler(t, clock, 3, time.Minute,
			stickyInstance(front, "front", true),
			stickyInstance(back, "back", true),
		)
		server := httptest.NewServer(handler)
		t.Cleanup(server.Close)
		return handler, server, front, back
	}

	t.Run("exhausted", func(t *testing.T) {
		handler, server, front, back := newHandler(t)
		logs := captureStreamLogs(t)
		headers := map[string]string{sessionHeader: "exhausted"}

		stickySend(t, server.URL, `{"model":"gpt-x"}`, headers)
		stickySetExhausted(handler.byProtocol[protocolOpenAI][1], true)
		front.setStatus(http.StatusOK)
		stickySend(t, server.URL, `{"model":"gpt-x"}`, headers)

		line := stickyRouteLine(t, logs())
		if want := "sticky=off pin=none order=front"; !strings.Contains(line, want) {
			t.Errorf("route line = %q, want %q", line, want)
		}
		if got := back.calls(); got != 1 {
			t.Errorf("exhausted back calls = %d, want 1", got)
		}
	})

	t.Run("locked", func(t *testing.T) {
		handler, server, front, back := newHandler(t)
		logs := captureStreamLogs(t)
		headers := map[string]string{sessionHeader: "locked"}

		stickySend(t, server.URL, `{"model":"gpt-x"}`, headers)
		if _, ok := handler.protocolRuntime(protocolOpenAI).lockInstance("front"); !ok {
			t.Fatal("lockInstance(front) failed")
		}
		front.setStatus(http.StatusOK)
		stickySend(t, server.URL, `{"model":"gpt-x"}`, headers)

		line := stickyRouteLine(t, logs())
		if want := "sticky=off pin=none order=front,back"; !strings.Contains(line, want) {
			t.Errorf("route line = %q, want %q", line, want)
		}
		if got := back.calls(); got != 1 {
			t.Errorf("back calls = %d, want 1 (locked front served)", got)
		}
	})
}

// M15hi: a session that drifted to B stays on B after A recovers (M191).
func TestStickyNoSwitchBackAfterRecovery(t *testing.T) {
	clock := &cbClock{now: time.Date(2026, 11, 21, 10, 0, 0, 0, time.UTC)}
	a := newCBBackend(t, http.StatusInternalServerError)
	b := newCBBackend(t, http.StatusOK)
	handler := newCBHandler(t, clock, 3, time.Minute,
		stickyInstance(a, "a", true),
		stickyInstance(b, "b", true),
	)
	server := httptest.NewServer(handler)
	t.Cleanup(server.Close)
	logs := captureStreamLogs(t)
	headers := map[string]string{sessionHeader: "drifted"}

	stickySend(t, server.URL, `{"model":"gpt-x"}`, headers)
	a.setStatus(http.StatusOK)
	if status, _ := stickySend(t, server.URL, `{"model":"gpt-x"}`, headers); status != http.StatusOK {
		t.Fatalf("second status = %d, want 200", status)
	}
	line := stickyRouteLine(t, logs())
	if want := "sticky=hit:b pin=none order=b,a"; !strings.Contains(line, want) {
		t.Errorf("route line = %q, want %q", line, want)
	}
	if got := a.calls(); got != 1 {
		t.Errorf("a calls = %d, want 1 (not pulled back by config order)", got)
	}
	if got := b.calls(); got != 2 {
		t.Errorf("b calls = %d, want 2", got)
	}
}

// M15hj: a success on a non-sticky instance never promotes it (M192).
func TestStickyNonStickyInstanceNotPromoted(t *testing.T) {
	clock := &cbClock{now: time.Date(2026, 11, 21, 10, 0, 0, 0, time.UTC)}
	a := newCBBackend(t, http.StatusInternalServerError)
	c := newCBBackend(t, http.StatusOK)
	handler := newCBHandler(t, clock, 3, time.Minute,
		stickyInstance(a, "a", true),
		stickyInstance(c, "c", false),
	)
	server := httptest.NewServer(handler)
	t.Cleanup(server.Close)
	logs := captureStreamLogs(t)
	headers := map[string]string{sessionHeader: "paid-fallback"}

	stickySend(t, server.URL, `{"model":"gpt-x"}`, headers)
	a.setStatus(http.StatusOK)
	stickySend(t, server.URL, `{"model":"gpt-x"}`, headers)

	line := stickyRouteLine(t, logs())
	if want := "sticky=off pin=none order=a,c"; !strings.Contains(line, want) {
		t.Errorf("route line = %q, want %q", line, want)
	}
	if got := a.calls(); got != 2 {
		t.Errorf("a calls = %d, want 2 (config order restored)", got)
	}
	if got := c.calls(); got != 1 {
		t.Errorf("c calls = %d, want 1", got)
	}
}

// M15hk: an entry older than 30 minutes is a miss and the chain order returns.
func TestStickyTTLExpiry(t *testing.T) {
	clock := &cbClock{now: time.Date(2026, 11, 21, 10, 0, 0, 0, time.UTC)}
	front := newCBBackend(t, http.StatusInternalServerError)
	back := newCBBackend(t, http.StatusOK)
	handler := newCBHandler(t, clock, 3, time.Minute,
		stickyInstance(front, "front", true),
		stickyInstance(back, "back", true),
	)
	server := httptest.NewServer(handler)
	t.Cleanup(server.Close)
	logs := captureStreamLogs(t)
	headers := map[string]string{sessionHeader: "expiring"}

	stickySend(t, server.URL, `{"model":"gpt-x"}`, headers)
	clock.Advance(31 * time.Minute)
	front.setStatus(http.StatusOK)
	stickySend(t, server.URL, `{"model":"gpt-x"}`, headers)

	line := stickyRouteLine(t, logs())
	if want := "sticky=miss pin=none order=front,back"; !strings.Contains(line, want) {
		t.Errorf("route line = %q, want %q", line, want)
	}
	if got := back.calls(); got != 1 {
		t.Errorf("back calls = %d, want 1 (memory expired)", got)
	}
}

// M15hl: at the capacity limit the least recently updated entry is evicted.
func TestSessionMemoryLRUEviction(t *testing.T) {
	base := time.Date(2026, 11, 21, 10, 0, 0, 0, time.UTC)
	now := base
	memory := newSessionMemory(func() time.Time { return now })
	key := func(i int) sessionKey {
		return sessionKey{proto: protocolOpenAI, session: fmt.Sprintf("%08x", i)}
	}
	for i := 0; i < sessionCapacity; i++ {
		now = base.Add(time.Duration(i) * time.Millisecond)
		memory.remember(key(i), "inst")
	}
	now = base.Add(3 * time.Second)
	memory.remember(key(0), "inst")
	now = base.Add(4 * time.Second)
	memory.remember(key(sessionCapacity), "inst")

	if name, ok := memory.lookup(key(0)); !ok || name != "inst" {
		t.Errorf("refreshed entry evicted: %q/%v", name, ok)
	}
	if _, ok := memory.lookup(key(1)); ok {
		t.Error("least recently updated entry survived the eviction")
	}
	for _, i := range []int{2, 10, sessionCapacity - 1, sessionCapacity} {
		if _, ok := memory.lookup(key(i)); !ok {
			t.Errorf("entry %d was evicted unexpectedly", i)
		}
	}
	memory.mu.Lock()
	got := len(memory.entries)
	memory.mu.Unlock()
	if got != sessionCapacity {
		t.Errorf("entries = %d, want %d", got, sessionCapacity)
	}
}

// M15hm: sticky only reorders the first round; breaker accounting and the
// §24.21 fallback round keep working as before.
func TestStickyKeepsFallbackAndBreakerSemantics(t *testing.T) {
	clock := &cbClock{now: time.Date(2026, 11, 21, 10, 0, 0, 0, time.UTC)}
	external := newCBBackend(t, http.StatusOK)
	b := newCBBackend(t, http.StatusInternalServerError)
	c := newCBBackend(t, http.StatusOK)
	handler := newCBHandler(t, clock, 3, time.Minute,
		cbOpenAIInstanceSticky(external, "external", true, "other"),
		stickyInstance(b, "b", true),
		stickyInstance(c, "c", true),
	)
	server := httptest.NewServer(handler)
	t.Cleanup(server.Close)
	logs := captureStreamLogs(t)
	headers := map[string]string{sessionHeader: "fallback"}

	stickySend(t, server.URL, `{"model":"gpt-x"}`, headers)
	b.setStatus(http.StatusInternalServerError)
	c.setStatus(http.StatusInternalServerError)
	if status, _ := stickySend(t, server.URL, `{"model":"gpt-x"}`, headers); status != http.StatusOK {
		t.Fatalf("second status = %d, want 200 from the fallback round", status)
	}

	line := stickyRouteLine(t, logs())
	if want := "sticky=hit:c pin=none order=c,b"; !strings.Contains(line, want) {
		t.Errorf("route line = %q, want %q", line, want)
	}
	if got := external.calls(); got != 1 {
		t.Errorf("external calls = %d, want 1 (fallback round)", got)
	}
	if got := b.calls(); got != 2 {
		t.Errorf("b calls = %d, want 2", got)
	}
	if got := c.calls(); got != 2 {
		t.Errorf("c calls = %d, want 2", got)
	}
	if got := streamInstanceFailures(handler, protocolOpenAI, 1); got != 2 {
		t.Errorf("b failures = %d, want 2 (breaker accounting unchanged)", got)
	}
	if got := streamInstanceFailures(handler, protocolOpenAI, 2); got != 1 {
		t.Errorf("c failures = %d, want 1", got)
	}
	if got := external.last().body; !strings.Contains(got, `"model":"other"`) {
		t.Errorf("fallback body = %s, want the instance's own mapped model", got)
	}
}

// cbOpenAIInstanceSticky is cbOpenAIInstance with an explicit sticky flag and a
// different model list, for the chain-external fallback candidate.
func cbOpenAIInstanceSticky(backend *cbBackend, name string, sticky bool, models ...string) config.Instance {
	inst := cbOpenAIInstance(backend, name, models...)
	inst.Sticky = sticky
	return inst
}

// M15hn: Anthropic cache counters (message_start and message_delta usage) reach
// the success log while the existing input accounting stays unchanged.
func TestCacheLogAnthropicStream(t *testing.T) {
	const events = `event: message_start
data: {"type":"message_start","message":{"usage":{"input_tokens":181,"cache_read_input_tokens":8448,"cache_creation_input_tokens":0,"output_tokens":1}}}

event: message_delta
data: {"type":"message_delta","usage":{"output_tokens":5}}

event: message_stop
data: {"type":"message_stop"}

`
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, events)
	}))
	t.Cleanup(upstream.Close)
	handler := newStreamHandler(t, Options{},
		streamAnthropicInstance(upstream.URL, "anth", 2*time.Second))
	server := httptest.NewServer(handler)
	t.Cleanup(server.Close)
	logs := captureStreamLogs(t)

	status, _, err := doStreamRequest(t, server.URL, protocolAnthropic,
		`{"model":"sonnet","messages":[{"role":"user","content":"hi"}]}`)
	if err != nil {
		t.Fatalf("read stream: %v", err)
	}
	if status != http.StatusOK {
		t.Fatalf("status = %d, want 200", status)
	}
	line := stickyLogLine(t, logs(), " -> anth/")
	for _, want := range []string{"↑8629 ↓5", "cache=read=8448 create=0"} {
		if !strings.Contains(line, want) {
			t.Errorf("log line missing %q: %s", want, line)
		}
	}
}

// M15ho: OpenAI prompt_cache_hit/miss map to read/create.
func TestCacheLogOpenAIPromptCache(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, `{"id":"x","usage":{"prompt_tokens":100,"completion_tokens":5,`+
			`"prompt_cache_hit_tokens":1024,"prompt_cache_miss_tokens":128}}`)
	}))
	t.Cleanup(upstream.Close)
	handler := newStreamHandler(t, Options{},
		streamOpenAIInstance(upstream.URL, "oa", 2*time.Second, "gpt-x"))
	server := httptest.NewServer(handler)
	t.Cleanup(server.Close)
	logs := captureStreamLogs(t)

	if status, _ := stickySend(t, server.URL, `{"model":"gpt-x"}`, nil); status != http.StatusOK {
		t.Fatalf("status = %d, want 200", status)
	}
	line := stickyLogLine(t, logs(), " -> oa/gpt-x")
	for _, want := range []string{"↑100 ↓5", "cache=read=1024 create=128"} {
		if !strings.Contains(line, want) {
			t.Errorf("log line missing %q: %s", want, line)
		}
	}
}

// M15hp/M196: a response without cache fields logs cache=- and the observation
// adds no statistics: token accounting is the pre-existing one.
func TestCacheLogMissingFieldsAndStatsUnchanged(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, `{"id":"x","usage":{"prompt_tokens":100,"completion_tokens":5}}`)
	}))
	t.Cleanup(upstream.Close)
	handler := newStreamHandler(t, Options{},
		streamOpenAIInstance(upstream.URL, "oa", 2*time.Second, "gpt-x"))
	handler.monitor = newMonitorHub()
	server := httptest.NewServer(handler)
	t.Cleanup(server.Close)
	logs := captureStreamLogs(t)

	before := handler.monitor.stats.snapshot(0, time.Now())
	if status, _ := stickySend(t, server.URL, `{"model":"gpt-x"}`, nil); status != http.StatusOK {
		t.Fatalf("status = %d, want 200", status)
	}
	line := stickyLogLine(t, logs(), " -> oa/gpt-x")
	if !strings.Contains(line, "cache=-") {
		t.Errorf("log line missing cache=-: %s", line)
	}
	after := handler.monitor.stats.snapshot(0, time.Now())
	if got := after.Requests.Total - before.Requests.Total; got != 1 {
		t.Errorf("requests.total delta = %d, want 1", got)
	}
	if got := after.InTokens - before.InTokens; got != 100 {
		t.Errorf("inTokens delta = %d, want 100", got)
	}
	if got := after.OutTokens - before.OutTokens; got != 5 {
		t.Errorf("outTokens delta = %d, want 5", got)
	}
	encoded, err := json.Marshal(after)
	if err != nil {
		t.Fatalf("marshal stats: %v", err)
	}
	if strings.Contains(string(encoded), "cache") {
		t.Errorf("stats snapshot gained a cache field: %s", encoded)
	}
}

// M15hq: sticky survives config parse/marshal and the visual page keeps it.
func TestStickyConfigRoundTripAndUI(t *testing.T) {
	cfg, err := config.Parse([]byte(`{"auth_token":"t","instances":{"anthropic":[` +
		`{"name":"a","base_url":"http://127.0.0.1:1","api_key":"k","roles":{"sonnet":"m"},"sticky":true}]}}`))
	if err != nil {
		t.Fatalf("parse config: %v", err)
	}
	if !cfg.Instances[0].Sticky {
		t.Fatal("sticky=true was not parsed")
	}
	encoded, err := json.Marshal(cfg)
	if err != nil {
		t.Fatalf("marshal config: %v", err)
	}
	if !strings.Contains(string(encoded), `"sticky":true`) {
		t.Errorf("marshaled config lost sticky: %s", encoded)
	}

	plain, err := config.Parse([]byte(`{"auth_token":"t","instances":{"openai":[` +
		`{"base_url":"http://127.0.0.1:1","api_key":"k","models":["m"]}]}}`))
	if err != nil {
		t.Fatalf("parse config without sticky: %v", err)
	}
	if plain.Instances[0].Sticky {
		t.Error("missing sticky must default to false")
	}
	encoded, err = json.Marshal(plain)
	if err != nil {
		t.Fatalf("marshal config without sticky: %v", err)
	}
	if strings.Contains(string(encoded), "sticky") {
		t.Errorf("false sticky must stay omitted: %s", encoded)
	}

	page, err := os.ReadFile("../web/index.html")
	if err != nil {
		t.Fatalf("read web page: %v", err)
	}
	for _, want := range []string{
		"inst.sticky = raw.sticky === true;",
		"stickyInput.checked = inst.sticky === true;",
		"if (inst.sticky === true)",
		"item.sticky = true;",
		"会话粘连（sticky）",
	} {
		if !strings.Contains(string(page), want) {
			t.Errorf("index.html missing %q", want)
		}
	}
}
