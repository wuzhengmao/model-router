package proxy

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// §24.35 M15id–M15im：会话级路由锁定。

// pinSend 发送一条协议正确的请求，并可附加额外请求头。
func pinSend(t *testing.T, serverURL string, proto protocol, body string, headers map[string]string) (int, string) {
	t.Helper()
	req, err := http.NewRequest(http.MethodPost, serverURL+cbPath(proto), strings.NewReader(body))
	if err != nil {
		t.Fatalf("build request: %v", err)
	}
	if proto == protocolAnthropic {
		req.Header.Set("x-api-key", "tok")
	} else {
		req.Header.Set("Authorization", "Bearer tok")
	}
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

// M15id：pin 只把 Anthropic 请求路由到指定实例，且由该实例用自己的映射改写角色。
func TestPinRoutesAnthropicToRequestedInstance(t *testing.T) {
	clock := &cbClock{now: time.Date(2026, 12, 6, 10, 0, 0, 0, time.UTC)}
	pinned := newCBBackend(t, http.StatusOK)
	other := newCBBackend(t, http.StatusOK)
	handler := newCBHandler(t, clock, 3, time.Minute,
		cbAnthropicInstance(other, "Other", map[string]string{"sonnet": "model-small"}, 2*time.Second),
		cbAnthropicInstance(pinned, "Demo", map[string]string{"sonnet": "model-large"}, 2*time.Second),
	)
	server := httptest.NewServer(handler)
	t.Cleanup(server.Close)

	status, body := pinSend(t, server.URL, protocolAnthropic,
		`{"model":"sonnet","messages":[]}`, map[string]string{pinHeader: "Demo"})
	if status != http.StatusOK {
		t.Fatalf("status = %d, want 200; body %s", status, body)
	}
	if !strings.Contains(body, `{"id":"ok"}`) {
		t.Errorf("response body = %s, want the upstream response forwarded", body)
	}
	if pinned.calls() != 1 || other.calls() != 0 {
		t.Fatalf("calls = Demo:%d Other:%d, want 1/0", pinned.calls(), other.calls())
	}
	if got := pinned.last().body; !strings.Contains(got, `"model":"model-large"`) || strings.Contains(got, `"sonnet"`) {
		t.Errorf("upstream body = %s, want the pinned instance's own mapping", got)
	}
}

// M15ie：pin 实例熔断后，下一个 pin 请求返回 503，且没有任何同协议实例收到请求
// （“不切换”的核心证据）。
func TestPinBreakerOpenRejectsWithoutFailover(t *testing.T) {
	clock := &cbClock{now: time.Date(2026, 12, 6, 10, 0, 0, 0, time.UTC)}
	pinned := newCBBackend(t, http.StatusInternalServerError)
	peer := newCBBackend(t, http.StatusOK)
	handler := newCBHandler(t, clock, 2, time.Minute,
		cbOpenAIInstance(pinned, "Demo", "model-large"),
		cbOpenAIInstance(peer, "Other", "model-small"),
	)
	server := httptest.NewServer(handler)
	t.Cleanup(server.Close)

	headers := map[string]string{pinHeader: "Demo", sessionHeader: "pin-breaker"}
	for i := 0; i < 2; i++ {
		if status, body := pinSend(t, server.URL, protocolOpenAI, `{"model":"model-large","messages":[]}`, headers); status != http.StatusInternalServerError {
			t.Fatalf("request %d status = %d, want 500; body %s", i+1, status, body)
		}
	}
	if !handler.byProtocol[protocolOpenAI][0].isOpen() {
		t.Fatal("pinned instance is not open after reaching the failure threshold")
	}

	status, body := pinSend(t, server.URL, protocolOpenAI, `{"model":"model-large","messages":[]}`, headers)
	if status != http.StatusServiceUnavailable {
		t.Fatalf("status = %d, want 503; body %s", status, body)
	}
	if want := "pinned instance unavailable: Demo (breaker open)"; !strings.Contains(body, want) {
		t.Errorf("body = %s, want %q", body, want)
	}
	if pinned.calls() != 2 {
		t.Errorf("pinned upstream calls = %d, want 2 (no request after open)", pinned.calls())
	}
	if peer.calls() != 0 {
		t.Errorf("peer calls = %d, want 0 (pin never fails over)", peer.calls())
	}
	if got := streamInstanceFailures(handler, protocolOpenAI, 0); got != 2 {
		t.Errorf("pinned failures = %d, want 2 (M219 counts pin failures)", got)
	}
}

// M15if/M15if2：未知、空串或纯空白 pin 返回协议格式的 400，绝不触达上游；
// 不带 pin 仍走自动路由。
func TestPinInvalidNameAndBlankRejected(t *testing.T) {
	clock := &cbClock{now: time.Date(2026, 12, 6, 10, 0, 0, 0, time.UTC)}
	first := newCBBackend(t, http.StatusOK)
	second := newCBBackend(t, http.StatusOK)
	anth := newCBBackend(t, http.StatusOK)
	handler := newCBHandler(t, clock, 3, time.Minute,
		cbOpenAIInstance(first, "Demo", "model-large"),
		cbOpenAIInstance(second, "Other", "model-small"),
		cbAnthropicInstance(anth, "Anth", map[string]string{"sonnet": "model-large"}, 2*time.Second),
	)
	server := httptest.NewServer(handler)
	t.Cleanup(server.Close)

	for _, tc := range []struct {
		name  string
		value string
	}{
		{"unknown", "Ghost"},
		{"empty", ""},
		{"whitespace", "   "},
	} {
		t.Run(tc.name, func(t *testing.T) {
			status, body := pinSend(t, server.URL, protocolOpenAI,
				`{"model":"model-large","messages":[]}`, map[string]string{pinHeader: tc.value})
			if status != http.StatusBadRequest {
				t.Fatalf("status = %d, want 400; body %s", status, body)
			}
			if !strings.Contains(body, errInvalidPinnedInstance) {
				t.Errorf("body = %s, want %q", body, errInvalidPinnedInstance)
			}
		})
	}

	// M214 要求错误体遵循请求协议格式。
	status, body := pinSend(t, server.URL, protocolAnthropic,
		`{"model":"sonnet","messages":[]}`, map[string]string{pinHeader: "Ghost"})
	if status != http.StatusBadRequest {
		t.Fatalf("anthropic status = %d, want 400; body %s", status, body)
	}
	if !strings.Contains(body, `"type":"invalid_request_error"`) || !strings.Contains(body, errInvalidPinnedInstance) {
		t.Errorf("anthropic body = %s, want an invalid_request_error with %q", body, errInvalidPinnedInstance)
	}

	if first.calls() != 0 || second.calls() != 0 || anth.calls() != 0 {
		t.Fatalf("upstream calls = %d/%d/%d, want 0/0/0", first.calls(), second.calls(), anth.calls())
	}

	// 对照：完全不带请求头时仍走自动路由。
	status, body = pinSend(t, server.URL, protocolOpenAI,
		`{"model":"model-large","messages":[]}`, nil)
	if status != http.StatusOK {
		t.Fatalf("no-pin status = %d, want 200; body %s", status, body)
	}
	if first.calls() != 1 {
		t.Errorf("no-pin first calls = %d, want 1", first.calls())
	}
}

// M15ig：pin 请求遇到上游非 2xx 时原样转发（不转成 502），并且仍计入熔断失败。
func TestPinUpstream400ForwardedAndCounted(t *testing.T) {
	const upstreamBody = `{"error":{"message":"upstream rejected the request"}}`
	var calls atomic.Int32
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		_, _ = io.Copy(io.Discard, r.Body)
		w.WriteHeader(http.StatusBadRequest)
		_, _ = io.WriteString(w, upstreamBody)
	}))
	t.Cleanup(upstream.Close)

	clock := &cbClock{now: time.Date(2026, 12, 6, 10, 0, 0, 0, time.UTC)}
	peer := newCBBackend(t, http.StatusOK)
	handler := newCBHandler(t, clock, 3, time.Minute,
		streamOpenAIInstance(upstream.URL, "Demo", 2*time.Second, "model-large"),
		cbOpenAIInstance(peer, "Other", "model-small"),
	)
	server := httptest.NewServer(handler)
	t.Cleanup(server.Close)

	status, body := pinSend(t, server.URL, protocolOpenAI,
		`{"model":"model-large","messages":[]}`, map[string]string{pinHeader: "Demo"})
	if status != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400; body %s", status, body)
	}
	if body != upstreamBody {
		t.Errorf("body = %s, want the upstream body verbatim %s", body, upstreamBody)
	}
	if got := calls.Load(); got != 1 {
		t.Errorf("upstream calls = %d, want 1", got)
	}
	if peer.calls() != 0 {
		t.Errorf("peer calls = %d, want 0", peer.calls())
	}
	if got := streamInstanceFailures(handler, protocolOpenAI, 0); got != 1 {
		t.Errorf("pinned failures = %d, want 1 (M219)", got)
	}
}

// M15ih：全局实例锁定优先于客户端 pin。pin 只被记录、不改变锁定链；
// 锁定期间未知 pin 也被忽略。
func TestPinIgnoredUnderGlobalLock(t *testing.T) {
	newLocked := func(t *testing.T) (*Handler, *httptest.Server, *cbBackend, *cbBackend) {
		t.Helper()
		clock := &cbClock{now: time.Date(2026, 12, 6, 10, 0, 0, 0, time.UTC)}
		demo := newCBBackend(t, http.StatusOK)
		back := newCBBackend(t, http.StatusOK)
		handler := newCBHandler(t, clock, 3, time.Minute,
			cbOpenAIInstance(demo, "Demo", "model-large"),
			cbOpenAIInstance(back, "back", "model-small"),
		)
		if _, ok := handler.protocolRuntime(protocolOpenAI).lockInstance("back"); !ok {
			t.Fatal("lockInstance(back) failed")
		}
		server := httptest.NewServer(handler)
		t.Cleanup(server.Close)
		return handler, server, demo, back
	}

	t.Run("pin recorded but ignored", func(t *testing.T) {
		_, server, demo, back := newLocked(t)
		logs := captureStreamLogs(t)
		status, body := pinSend(t, server.URL, protocolOpenAI,
			`{"model":"model-large","messages":[]}`,
			map[string]string{pinHeader: "Demo", sessionHeader: "locked-pin"})
		if status != http.StatusOK {
			t.Fatalf("status = %d, want 200; body %s", status, body)
		}
		if demo.calls() != 0 || back.calls() != 1 {
			t.Errorf("calls = Demo:%d back:%d, want 0/1 (global lock wins)", demo.calls(), back.calls())
		}
		line := stickyRouteLine(t, logs())
		if !strings.Contains(line, "pin=Demo") || !strings.Contains(line, "order=back,Demo") {
			t.Errorf("route line = %q, want pin=Demo order=back,Demo", line)
		}
	})

	t.Run("unknown pin ignored", func(t *testing.T) {
		_, server, demo, back := newLocked(t)
		logs := captureStreamLogs(t)
		status, body := pinSend(t, server.URL, protocolOpenAI,
			`{"model":"model-large","messages":[]}`,
			map[string]string{pinHeader: "Ghost", sessionHeader: "locked-pin-unknown"})
		if status != http.StatusOK {
			t.Fatalf("status = %d, want 200 (lockedMode is unchanged); body %s", status, body)
		}
		if demo.calls() != 0 || back.calls() != 1 {
			t.Errorf("calls = Demo:%d back:%d, want 0/1", demo.calls(), back.calls())
		}
		if line := stickyRouteLine(t, logs()); !strings.Contains(line, "pin=Ghost") {
			t.Errorf("route line = %q, want pin=Ghost", line)
		}
	})

	t.Run("blank pin ignored", func(t *testing.T) {
		_, server, demo, back := newLocked(t)
		logs := captureStreamLogs(t)
		status, body := pinSend(t, server.URL, protocolOpenAI,
			`{"model":"model-large","messages":[]}`,
			map[string]string{pinHeader: "   ", sessionHeader: "locked-pin-blank"})
		if status != http.StatusOK {
			t.Fatalf("status = %d, want 200 (M217 skips M214 under lock); body %s", status, body)
		}
		if demo.calls() != 0 || back.calls() != 1 {
			t.Errorf("calls = Demo:%d back:%d, want 0/1", demo.calls(), back.calls())
		}
		if line := stickyRouteLine(t, logs()); !strings.Contains(line, "pin=none") {
			t.Errorf("route line = %q, want pin=none for a blank pin under lock", line)
		}
	})
}

// M15ii：不带 pin 头时既有候选链与补漏语义不变；route 日志只多出 pin=none。
func TestPinAbsentKeepsExistingRouting(t *testing.T) {
	clock := &cbClock{now: time.Date(2026, 12, 6, 10, 0, 0, 0, time.UTC)}
	front := newCBBackend(t, http.StatusInternalServerError)
	back := newCBBackend(t, http.StatusOK)
	handler := newCBHandler(t, clock, 3, time.Minute,
		cbOpenAIInstance(front, "front", "model-large"),
		cbOpenAIInstance(back, "back", "model-large"),
	)
	server := httptest.NewServer(handler)
	t.Cleanup(server.Close)
	logs := captureStreamLogs(t)

	status, body := pinSend(t, server.URL, protocolOpenAI,
		`{"model":"model-large","messages":[]}`, map[string]string{sessionHeader: "no-pin"})
	if status != http.StatusOK {
		t.Fatalf("status = %d, want 200; body %s", status, body)
	}
	if front.calls() != 1 || back.calls() != 1 {
		t.Errorf("calls = front:%d back:%d, want 1/1 (existing failover)", front.calls(), back.calls())
	}
	line := stickyRouteLine(t, logs())
	if !strings.Contains(line, "pin=none") || !strings.Contains(line, "order=front,back") {
		t.Errorf("route line = %q, want pin=none order=front,back", line)
	}
}

// M15ij：pin 成功会更新粘性记忆；解除 pin 后同一会话可命中此前的 pin 实例。
func TestPinSuccessRemembersSessionForSticky(t *testing.T) {
	clock := &cbClock{now: time.Date(2026, 12, 6, 10, 0, 0, 0, time.UTC)}
	back := newCBBackend(t, http.StatusOK)
	demo := newCBBackend(t, http.StatusOK)
	handler := newCBHandler(t, clock, 3, time.Minute,
		stickyInstance(back, "back", true),
		stickyInstance(demo, "Demo", true),
	)
	server := httptest.NewServer(handler)
	t.Cleanup(server.Close)
	logs := captureStreamLogs(t)

	status, body := pinSend(t, server.URL, protocolOpenAI, `{"model":"gpt-x"}`,
		map[string]string{pinHeader: "Demo", sessionHeader: "pin-sticky"})
	if status != http.StatusOK {
		t.Fatalf("pinned status = %d, want 200; body %s", status, body)
	}
	if demo.calls() != 1 || back.calls() != 0 {
		t.Fatalf("pinned calls = Demo:%d back:%d, want 1/0", demo.calls(), back.calls())
	}
	if line := stickyRouteLine(t, logs()); !strings.Contains(line, "sticky=miss pin=Demo order=Demo") {
		t.Errorf("pinned route line = %q, want sticky=miss pin=Demo order=Demo", line)
	}

	status, body = pinSend(t, server.URL, protocolOpenAI, `{"model":"gpt-x"}`,
		map[string]string{sessionHeader: "pin-sticky"})
	if status != http.StatusOK {
		t.Fatalf("unpinned status = %d, want 200; body %s", status, body)
	}
	if demo.calls() != 2 || back.calls() != 0 {
		t.Errorf("unpinned calls = Demo:%d back:%d, want 2/0 (sticky hit)", demo.calls(), back.calls())
	}
	if line := stickyRouteLine(t, logs()); !strings.Contains(line, "sticky=hit:Demo pin=none order=Demo,back") {
		t.Errorf("unpinned route line = %q, want sticky=hit:Demo pin=none order=Demo,back", line)
	}
}

// M15ik：pin 与会话头不会到达上游；其余请求头与请求体逐字节不变。
func TestPinHeadersNotForwardedUpstream(t *testing.T) {
	clock := &cbClock{now: time.Date(2026, 12, 6, 10, 0, 0, 0, time.UTC)}
	backend := newCBBackend(t, http.StatusOK)
	handler := newCBHandler(t, clock, 3, time.Minute,
		cbOpenAIInstance(backend, "Demo", "gpt-x"),
	)
	server := httptest.NewServer(handler)
	t.Cleanup(server.Close)

	const body = `{"model":"gpt-x","metadata":{"user_id":"{\"session_id\":\"s1\"}"},"messages":[]}`
	status, respBody := pinSend(t, server.URL, protocolOpenAI, body, map[string]string{
		pinHeader:     "Demo",
		sessionHeader: "sess-1",
		"X-Keep":      "keep-me",
	})
	if status != http.StatusOK {
		t.Fatalf("status = %d, want 200; body %s", status, respBody)
	}
	got := backend.last()
	if value := got.header.Get(pinHeader); value != "" {
		t.Errorf("upstream %s = %q, want stripped", pinHeader, value)
	}
	if value := got.header.Get(sessionHeader); value != "" {
		t.Errorf("upstream %s = %q, want stripped", sessionHeader, value)
	}
	if value := got.header.Get("X-Keep"); value != "keep-me" {
		t.Errorf("upstream X-Keep = %q, want keep-me", value)
	}
	if got.body != body {
		t.Errorf("upstream body = %s, want byte-identical %s", got.body, body)
	}
}

// M15il：pin 只在请求所在协议的实例集中解析。
func TestPinProtocolIsolation(t *testing.T) {
	clock := &cbClock{now: time.Date(2026, 12, 6, 10, 0, 0, 0, time.UTC)}
	openBackend := newCBBackend(t, http.StatusOK)
	anthBackend := newCBBackend(t, http.StatusOK)
	handler := newCBHandler(t, clock, 3, time.Minute,
		cbOpenAIInstance(openBackend, "Demo", "model-large"),
		cbAnthropicInstance(anthBackend, "AnthOnly", map[string]string{"sonnet": "model-large"}, 2*time.Second),
	)
	server := httptest.NewServer(handler)
	t.Cleanup(server.Close)

	status, body := pinSend(t, server.URL, protocolOpenAI,
		`{"model":"model-large","messages":[]}`, map[string]string{pinHeader: "AnthOnly"})
	if status != http.StatusBadRequest || !strings.Contains(body, errInvalidPinnedInstance) {
		t.Fatalf("openai status/body = %d/%s, want 400 with %q", status, body, errInvalidPinnedInstance)
	}

	status, body = pinSend(t, server.URL, protocolAnthropic,
		`{"model":"sonnet","messages":[]}`, map[string]string{pinHeader: "Demo"})
	if status != http.StatusBadRequest || !strings.Contains(body, errInvalidPinnedInstance) {
		t.Fatalf("anthropic status/body = %d/%s, want 400 with %q", status, body, errInvalidPinnedInstance)
	}
	if openBackend.calls() != 0 || anthBackend.calls() != 0 {
		t.Errorf("calls = openai:%d anthropic:%d, want 0/0", openBackend.calls(), anthBackend.calls())
	}
}

// M15im：route 行携带 pin=<none|实例名>；pin 生效时 order 为单元素，
// 无 pin 时保持正常顺序。
func TestPinRouteLogFields(t *testing.T) {
	clock := &cbClock{now: time.Date(2026, 12, 6, 10, 0, 0, 0, time.UTC)}
	demo := newCBBackend(t, http.StatusOK)
	back := newCBBackend(t, http.StatusOK)
	handler := newCBHandler(t, clock, 3, time.Minute,
		cbOpenAIInstance(demo, "Demo", "gpt-x"),
		cbOpenAIInstance(back, "back", "gpt-x"),
	)
	server := httptest.NewServer(handler)
	t.Cleanup(server.Close)
	logs := captureStreamLogs(t)

	status, body := pinSend(t, server.URL, protocolOpenAI, `{"model":"gpt-x"}`,
		map[string]string{pinHeader: "Demo", sessionHeader: "pin-log"})
	if status != http.StatusOK {
		t.Fatalf("pinned status = %d, want 200; body %s", status, body)
	}
	line := stickyRouteLine(t, logs())
	if !strings.Contains(line, "pin=Demo") {
		t.Errorf("pinned route line = %q, want pin=Demo", line)
	}
	if _, order, ok := strings.Cut(line, "order="); !ok || order != "Demo" {
		t.Errorf("pinned order = %q (found=%v), want the single element Demo", order, ok)
	}

	status, body = pinSend(t, server.URL, protocolOpenAI, `{"model":"gpt-x"}`,
		map[string]string{sessionHeader: "pin-log"})
	if status != http.StatusOK {
		t.Fatalf("unpinned status = %d, want 200; body %s", status, body)
	}
	line = stickyRouteLine(t, logs())
	if !strings.Contains(line, "pin=none") || !strings.Contains(line, "order=Demo,back") {
		t.Errorf("unpinned route line = %q, want pin=none order=Demo,back", line)
	}
}

// M215（补充）：配额耗尽走同一条 503 拒绝路径，使用自己的原因文本。
func TestPinExhaustedRejected(t *testing.T) {
	clock := &cbClock{now: time.Date(2026, 12, 6, 10, 0, 0, 0, time.UTC)}
	demo := newCBBackend(t, http.StatusOK)
	peer := newCBBackend(t, http.StatusOK)
	handler := newCBHandler(t, clock, 3, time.Minute,
		cbOpenAIInstance(demo, "Demo", "model-large"),
		cbOpenAIInstance(peer, "Other", "model-small"),
	)
	stickySetExhausted(handler.byProtocol[protocolOpenAI][0], true)
	server := httptest.NewServer(handler)
	t.Cleanup(server.Close)

	status, body := pinSend(t, server.URL, protocolOpenAI,
		`{"model":"model-large","messages":[]}`, map[string]string{pinHeader: "Demo"})
	if status != http.StatusServiceUnavailable {
		t.Fatalf("status = %d, want 503; body %s", status, body)
	}
	if want := "pinned instance unavailable: Demo (quota exhausted)"; !strings.Contains(body, want) {
		t.Errorf("body = %s, want %q", body, want)
	}
	if demo.calls() != 0 || peer.calls() != 0 {
		t.Errorf("calls = Demo:%d Other:%d, want 0/0", demo.calls(), peer.calls())
	}
}
