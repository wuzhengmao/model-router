package proxy

import (
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"log"
	"net/http"
	"strings"
	"sync"
	"time"
)

// §24.33 M187–M194: instance-level session affinity and the route log.
const (
	// sessionTTL bounds how long a remembered session keeps its instance.
	sessionTTL = 30 * time.Minute
	// sessionCapacity caps the number of remembered sessions; the oldest
	// entry is evicted when a new session arrives at the cap.
	sessionCapacity = 2048
	// sessionHeader carries the session id of clients that do not send
	// metadata (dsh sends it on every call).
	sessionHeader = "x-deepseek-harness-session-id"
	// §24.35 M212：pinHeader 声明本请求要钉住的实例名；该头只在客户端与
	// 网关之间使用，构造上游请求前必须删除。
	pinHeader = "x-model-router-pin"
)

// errInvalidPinnedInstance 是 M214 对空值、纯空白或未知实例名的客户端错误。
const errInvalidPinnedInstance = "invalid pinned instance"

// sessionKey scopes the memory per protocol: the same session id on the
// anthropic and openai sides never shares an entry (M189).
type sessionKey struct {
	proto   protocol
	session string
}

type sessionMemoryEntry struct {
	instName string
	updated  time.Time
}

// sessionMemory is the process-local session→instance memory of M189. It is
// guarded by mu because serveChain runs concurrently, and it never persists:
// a restart simply misses every session once.
type sessionMemory struct {
	mu      sync.Mutex
	entries map[sessionKey]sessionMemoryEntry
	now     func() time.Time
}

func newSessionMemory(now func() time.Time) *sessionMemory {
	return &sessionMemory{entries: make(map[sessionKey]sessionMemoryEntry), now: now}
}

// lookup returns the instance name remembered for key. Expired entries are
// dropped on read and count as a miss.
func (m *sessionMemory) lookup(key sessionKey) (string, bool) {
	now := m.now()
	m.mu.Lock()
	defer m.mu.Unlock()
	entry, ok := m.entries[key]
	if !ok {
		return "", false
	}
	if now.Sub(entry.updated) > sessionTTL {
		delete(m.entries, key)
		return "", false
	}
	return entry.instName, true
}

// remember records a successful instance for key and refreshes the TTL. At the
// capacity limit expired entries are purged first, then the least recently
// updated entry is evicted (M189).
func (m *sessionMemory) remember(key sessionKey, instName string) {
	now := m.now()
	m.mu.Lock()
	defer m.mu.Unlock()
	if _, exists := m.entries[key]; !exists && len(m.entries) >= sessionCapacity {
		m.purgeExpiredLocked(now)
		if len(m.entries) >= sessionCapacity {
			m.evictOldestLocked()
		}
	}
	m.entries[key] = sessionMemoryEntry{instName: instName, updated: now}
}

func (m *sessionMemory) purgeExpiredLocked(now time.Time) {
	for key, entry := range m.entries {
		if now.Sub(entry.updated) > sessionTTL {
			delete(m.entries, key)
		}
	}
}

func (m *sessionMemory) evictOldestLocked() {
	var oldestKey sessionKey
	var oldest time.Time
	first := true
	for key, entry := range m.entries {
		if first || entry.updated.Before(oldest) {
			oldestKey, oldest, first = key, entry.updated, false
		}
	}
	if !first {
		delete(m.entries, oldestKey)
	}
}

// requestSession resolves the §24.33 M187 session identifier and its source.
// The dsh header wins; otherwise metadata.user_id.session_id is hashed by the
// existing §24.26 parser. Both paths yield 8 lowercase hex characters, so no
// client identifier reaches the log verbatim.
func requestSession(r *http.Request, body []byte) (key, src string) {
	if id := strings.TrimSpace(r.Header.Get(sessionHeader)); id != "" {
		sum := sha256.Sum256([]byte(id))
		return fmt.Sprintf("%x", sum[:4]), "header"
	}
	var envelope struct {
		Metadata json.RawMessage `json:"metadata"`
	}
	if err := json.Unmarshal(body, &envelope); err == nil {
		if hash := sessionHash(envelope.Metadata); hash != "-" {
			return hash, "metadata"
		}
	}
	return "", "none"
}

// requestPin 返回 §24.35 M212 的 pin（已去空白）以及请求是否带了该头。
// 该区分是必要的：没带头表示自动路由，带了空值则由 M214 拒绝。
func requestPin(r *http.Request) (name string, present bool) {
	values := r.Header.Values(pinHeader)
	if len(values) == 0 {
		return "", false
	}
	return strings.TrimSpace(values[0]), true
}

// findInstanceByName 实现 M213 的协议隔离：serveChain 传入的是
// h.byProtocol[proto]，因此同名实例不会跨协议命中。
func findInstanceByName(insts []*instanceRuntime, name string) *instanceRuntime {
	for _, inst := range insts {
		if inst.name == name {
			return inst
		}
	}
	return nil
}

// pinUnavailableReason 实现 M215。displayState 沿用既有优先级
// （配额耗尽优先于熔断），因此同时不可用时报告的原因与 /api/stats 一致。
func pinUnavailableReason(inst *instanceRuntime) string {
	state, _, _ := inst.displayState()
	switch state {
	case stateExhausted:
		return "quota exhausted"
	case stateOpen:
		return "breaker open"
	}
	return ""
}

// promoteSticky moves the remembered instance to the front of the first-round
// attempts (M190). The remaining candidates keep their relative order. It
// returns false without touching attempts when the entry names no candidate or
// the instance is not sticky, open or exhausted.
func promoteSticky(attempts []*candidate, instName string) bool {
	for i, cand := range attempts {
		if cand.inst.name != instName {
			continue
		}
		if !cand.inst.sticky || cand.inst.isOpen() || cand.inst.isExhausted() {
			return false
		}
		if i > 0 {
			copy(attempts[1:i+1], attempts[:i])
			attempts[0] = cand
		}
		return true
	}
	return false
}

// rememberSession records the instance that served a successful request. It is
// called next to recordSuccess but intentionally does not share its locked-
// protocol exemption: the memory only becomes useful once the lock is released.
// An instance without a name is never remembered: the memory is keyed by the
// instance name, so a nameless entry could later be matched against the wrong
// candidate by promoteSticky.
func (h *Handler) rememberSession(session string, proto protocol, inst *instanceRuntime) {
	if session == "" || inst.name == "" {
		return
	}
	h.sessions.remember(sessionKey{proto: proto, session: session}, inst.name)
}

// logRouteSession 输出 §24.33 M194 的单行选路日志。order 是粘性提升后的
// 首轮尝试顺序；§24.35 M220 追加 pin 字段，未声明有效 pin 时为 "none"。
func logRouteSession(session, src, sticky, pin string, attempts []*candidate) {
	names := make([]string, 0, len(attempts))
	for _, cand := range attempts {
		names = append(names, cand.inst.name)
	}
	log.Printf("route session=%s src=%s sticky=%s pin=%s order=%s",
		session, src, sticky, pin, strings.Join(names, ","))
}
