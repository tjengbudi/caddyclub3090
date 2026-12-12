package modelalias

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/caddyserver/caddy/v2"
	"github.com/caddyserver/caddy/v2/caddyconfig/caddyfile"
	"github.com/caddyserver/caddy/v2/modules/caddyhttp"
)

// --- conversation keys -------------------------------------------------------

func TestKeyStableAcrossTurns(t *testing.T) {
	turn1 := `{"model":"m","messages":[
		{"role":"system","content":"be brief"},
		{"role":"user","content":"halo"}]}`
	turn2 := `{"model":"other","stream":true,"messages":[
		{"role":"system","content":"be brief"},
		{"role":"user","content":"halo"},
		{"role":"assistant","content":"hai"},
		{"role":"user","content":"apa kabar"}]}`
	k1, c1 := conversationKey([]byte(turn1))
	k2, c2 := conversationKey([]byte(turn2))
	if k1 == "" || k1 != k2 {
		t.Fatalf("keys differ: %q vs %q", k1, k2)
	}
	if c1 || !c2 {
		t.Fatalf("cont = %v, %v; want false, true", c1, c2)
	}
}

func TestKeyDiffersBetweenConversations(t *testing.T) {
	a, _ := conversationKey([]byte(`{"messages":[{"role":"user","content":"halo"}]}`))
	b, _ := conversationKey([]byte(`{"messages":[{"role":"user","content":"selamat pagi"}]}`))
	c, _ := conversationKey([]byte(`{"messages":[{"role":"system","content":"x"},{"role":"user","content":"halo"}]}`))
	if a == b || a == c || b == c {
		t.Fatalf("collision: %q %q %q", a, b, c)
	}
}

// Claude Code moves cache_control to the newest turns; the key must not move.
func TestKeyIgnoresCacheControl(t *testing.T) {
	turn1 := `{"system":[{"type":"text","text":"sys","cache_control":{"type":"ephemeral"}}],
		"messages":[{"role":"user","content":[{"type":"text","text":"fix bug","cache_control":{"type":"ephemeral"}}]}]}`
	turn2 := `{"system":[{"type":"text","text":"sys"}],
		"messages":[{"role":"user","content":[{"type":"text","text":"fix bug"}]},
		{"role":"assistant","content":[{"type":"tool_use","id":"t1","name":"Read","input":{}}]},
		{"role":"user","content":[{"type":"tool_result","tool_use_id":"t1","content":"ok","cache_control":{"type":"ephemeral"}}]}]}`
	k1, _ := conversationKey([]byte(turn1))
	k2, c2 := conversationKey([]byte(turn2))
	if k1 == "" || k1 != k2 || !c2 {
		t.Fatalf("k1=%q k2=%q cont=%v", k1, k2, c2)
	}
}

func TestKeyResponsesAndCompletions(t *testing.T) {
	k, c := conversationKey([]byte(`{"instructions":"i","input":"halo"}`))
	if k == "" || c {
		t.Fatalf("string input: %q %v", k, c)
	}
	k1, _ := conversationKey([]byte(`{"input":[{"role":"user","content":"halo"}]}`))
	k2, c2 := conversationKey([]byte(`{"input":[{"role":"user","content":"halo"},
		{"type":"function_call","name":"f","arguments":"{}","call_id":"c"},
		{"type":"function_call_output","call_id":"c","output":"x"}]}`))
	if k1 == "" || k1 != k2 || !c2 {
		t.Fatalf("items: %q %q %v", k1, k2, c2)
	}
	if k, c := conversationKey([]byte(`{"previous_response_id":"r1","input":"lanjut"}`)); k != "" || !c {
		t.Fatalf("previous_response_id: %q %v", k, c)
	}
	long := strings.Repeat("a", promptAnchorBytes)
	p1, _ := conversationKey([]byte(`{"prompt":"` + long + `x"}`))
	p2, _ := conversationKey([]byte(`{"prompt":"` + long + `yyy"}`))
	if p1 == "" || p1 != p2 {
		t.Fatalf("prompt: %q %q", p1, p2)
	}
}

func TestKeyNothingToAnchor(t *testing.T) {
	for _, b := range []string{`not json`, `{}`, `{"messages":[]}`, `{"messages":[{"role":"system","content":"x"}]}`} {
		if k, _ := conversationKey([]byte(b)); k != "" {
			t.Errorf("%s -> %q", b, k)
		}
	}
}

// --- scheduling --------------------------------------------------------------

func newTestPool(limit int, hold, ageAfter time.Duration) *pool {
	p := &pool{reserved: map[string]*reservation{}, seen: map[string]time.Time{}}
	p.configure(limit, hold, ageAfter, time.Hour)
	return p
}

// startWaiter queues a request and reports, on the returned channel, the
// release func once it gets a slot.
func startWaiter(t *testing.T, p *pool, key string, cont bool) <-chan func() {
	t.Helper()
	ch := make(chan func(), 1)
	go func() {
		rel, err := p.acquire(context.Background(), key, cont, 0)
		if err != nil {
			t.Errorf("acquire %q: %v", key, err)
			return
		}
		ch <- rel
	}()
	waitFor(t, func() bool {
		p.mu.Lock()
		defer p.mu.Unlock()
		for _, w := range p.waiters {
			if w.key == key {
				return true
			}
		}
		return false
	})
	return ch
}

func waitFor(t *testing.T, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatal("timed out")
		}
		time.Sleep(time.Millisecond)
	}
}

func mustAcquire(t *testing.T, p *pool, key string) func() {
	t.Helper()
	return mustAcquireTurn(t, p, key, false)
}

func mustAcquireTurn(t *testing.T, p *pool, key string, cont bool) func() {
	t.Helper()
	rel, err := p.acquire(context.Background(), key, cont, time.Second)
	if err != nil {
		t.Fatal(err)
	}
	return rel
}

func gotSlot(ch <-chan func()) (func(), bool) {
	select {
	case rel := <-ch:
		return rel, true
	case <-time.After(50 * time.Millisecond):
		return nil, false
	}
}

func TestCapAndContinuationFirst(t *testing.T) {
	p := newTestPool(3, -1, -1)
	r1, r2, r3 := mustAcquire(t, p, "a"), mustAcquire(t, p, "b"), mustAcquire(t, p, "c")

	newConv := startWaiter(t, p, "new", false) // arrives first
	contConv := startWaiter(t, p, "old", true) // arrives second, but continues

	if _, ok := gotSlot(newConv); ok {
		t.Fatal("4th request ran past the cap")
	}
	r1()
	relOld, ok := gotSlot(contConv)
	if !ok {
		t.Fatal("continuation did not get the freed slot")
	}
	if _, ok := gotSlot(newConv); ok {
		t.Fatal("new conversation jumped the continuation")
	}
	r2()
	relNew, ok := gotSlot(newConv)
	if !ok {
		t.Fatal("new conversation never ran")
	}
	r3()
	relOld()
	relNew()
}

func TestSeenKeyCountsAsContinuation(t *testing.T) {
	p := newTestPool(1, -1, -1)
	mustAcquire(t, p, "known")() // first sighting, done
	r := mustAcquire(t, p, "x")

	newConv := startWaiter(t, p, "fresh", false)
	known := startWaiter(t, p, "known", false) // body proved nothing; history does
	r()
	if _, ok := gotSlot(known); !ok {
		t.Fatal("recently seen conversation was not put first")
	}
	if _, ok := gotSlot(newConv); ok {
		t.Fatal("fresh conversation ran past the cap")
	}
}

func TestHoldKeepsSlotForNextTurn(t *testing.T) {
	p := newTestPool(1, 200*time.Millisecond, -1)
	rel := mustAcquireTurn(t, p, "agent", true)

	newConv := startWaiter(t, p, "other", false)
	rel() // turn ends; tool runs; slot stays with "agent"
	if _, ok := gotSlot(newConv); ok {
		t.Fatal("reserved slot went to a new conversation")
	}
	mustAcquire(t, p, "agent")() // next turn takes it at once, and holds it again
	// No next turn this time: the reservation lapses and the new one runs.
	select {
	case rel := <-newConv:
		rel()
	case <-time.After(2 * time.Second):
		t.Fatal("new conversation never ran after the reservation lapsed")
	}
}

func TestOneShotLeavesNoReservation(t *testing.T) {
	p := newTestPool(1, time.Hour, -1)
	mustAcquire(t, p, "single question")()
	p.mu.Lock()
	defer p.mu.Unlock()
	if len(p.reserved) != 0 {
		t.Fatal("a first-turn request reserved a slot")
	}
}

// A reservation only keeps new conversations out; a continuation already
// waiting is worth more than one that might arrive.
func TestContinuationTakesReservedSlot(t *testing.T) {
	p := newTestPool(1, time.Hour, -1)
	mustAcquireTurn(t, p, "agent", true)()
	rel, err := p.acquire(context.Background(), "other agent", true, 50*time.Millisecond)
	if err != nil {
		t.Fatal("continuation blocked by another conversation's reservation")
	}
	p.mu.Lock()
	n := len(p.reserved)
	p.mu.Unlock()
	if n != 0 {
		t.Fatalf("reservation kept after its slot was taken: %d", n)
	}
	agent := startWaiter(t, p, "agent", false) // its next turn queues as urgent
	rel()
	if r, ok := gotSlot(agent); ok {
		r()
	} else {
		t.Fatal("agent's next turn never ran")
	}
}

func TestHoldHandsStraightToQueuedTurn(t *testing.T) {
	p := newTestPool(1, time.Hour, -1)
	rel := mustAcquireTurn(t, p, "a", true)
	sameConv := startWaiter(t, p, "a", true) // parallel turn of the same conversation
	newConv := startWaiter(t, p, "b", false)
	rel()
	if _, ok := gotSlot(sameConv); !ok {
		t.Fatal("queued turn of the same conversation did not inherit the slot")
	}
	if _, ok := gotSlot(newConv); ok {
		t.Fatal("cap exceeded")
	}
}

func TestAgingPreventsStarvation(t *testing.T) {
	p := newTestPool(1, -1, 30*time.Millisecond)
	r := mustAcquire(t, p, "x")
	newConv := startWaiter(t, p, "new", false)
	time.Sleep(40 * time.Millisecond)
	contConv := startWaiter(t, p, "old", true)
	r()
	rel, ok := gotSlot(newConv)
	if !ok {
		t.Fatal("aged new conversation still lost to a later continuation")
	}
	rel()
	if rel, ok := gotSlot(contConv); ok {
		rel()
	} else {
		t.Fatal("continuation never ran")
	}
}

func TestMaxWaitAndCancel(t *testing.T) {
	p := newTestPool(1, -1, -1)
	r := mustAcquire(t, p, "x")
	if _, err := p.acquire(context.Background(), "y", false, 20*time.Millisecond); err != errQueueTimeout {
		t.Fatalf("err = %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error)
	go func() { _, err := p.acquire(ctx, "z", false, 0); done <- err }()
	waitFor(t, func() bool { p.mu.Lock(); defer p.mu.Unlock(); return len(p.waiters) == 1 })
	cancel()
	if err := <-done; err == nil {
		t.Fatal("cancelled wait returned a slot")
	}
	r()
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.inflight != 0 || len(p.waiters) != 0 {
		t.Fatalf("leak: inflight=%d waiters=%d", p.inflight, len(p.waiters))
	}
}

func TestNoSlotLeakUnderLoad(t *testing.T) {
	p := newTestPool(3, 2*time.Millisecond, 5*time.Millisecond)
	var wg sync.WaitGroup
	var mu sync.Mutex
	running, peak := 0, 0
	for i := 0; i < 200; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			key := []string{"a", "b", "c", "d", "e", ""}[i%6]
			rel, err := p.acquire(context.Background(), key, i%2 == 0, 0)
			if err != nil {
				t.Error(err)
				return
			}
			mu.Lock()
			running++
			if running > peak {
				peak = running
			}
			mu.Unlock()
			time.Sleep(time.Millisecond)
			mu.Lock()
			running--
			mu.Unlock()
			rel()
		}(i)
	}
	wg.Wait()
	if peak > 3 {
		t.Fatalf("peak concurrency %d > 3", peak)
	}
	waitFor(t, func() bool {
		p.mu.Lock()
		defer p.mu.Unlock()
		return p.inflight == 0 && len(p.reserved) == 0 && len(p.waiters) == 0
	})
}

// --- the handler -------------------------------------------------------------

func TestGateOnlyQueuesGenerations(t *testing.T) {
	g := &Gate{Pool: t.Name(), MaxInflight: 1, Hold: -1, MaxWait: caddy.Duration(20 * time.Millisecond)}
	if err := g.Provision(caddy.Context{}); err != nil {
		t.Fatal(err)
	}
	block := make(chan struct{})
	next := caddyhttp.HandlerFunc(func(w http.ResponseWriter, r *http.Request) error {
		if r.URL.Path == "/v1/chat/completions" {
			<-block
		}
		w.WriteHeader(200)
		return nil
	})

	body := `{"messages":[{"role":"user","content":"halo"}]}`
	go func() {
		req := httptest.NewRequest("POST", "/v1/chat/completions", strings.NewReader(body))
		g.ServeHTTP(httptest.NewRecorder(), req, next)
	}()
	waitFor(t, func() bool { return snapshotOf(t.Name()).Inflight == 1 })

	// Engine is full. Model listing and token counting still answer.
	for _, path := range []string{"/v1/models", "/v1/messages/count_tokens"} {
		rec := httptest.NewRecorder()
		g.ServeHTTP(rec, httptest.NewRequest("POST", path, strings.NewReader(body)), next)
		if rec.Code != 200 {
			t.Fatalf("%s: %d", path, rec.Code)
		}
	}
	// A second generation waits max_wait, then gets a retryable 503.
	rec := httptest.NewRecorder()
	g.ServeHTTP(rec, httptest.NewRequest("POST", "/v1/messages", strings.NewReader(body)), next)
	if rec.Code != 503 || rec.Header().Get("Retry-After") == "" || !strings.Contains(rec.Body.String(), "overloaded_error") {
		t.Fatalf("got %d %q", rec.Code, rec.Body.String())
	}
	close(block)
	waitFor(t, func() bool { return snapshotOf(t.Name()).Inflight == 0 })
}

func snapshotOf(name string) poolStats {
	for _, s := range snapshot() {
		if s.Pool == name {
			return s
		}
	}
	return poolStats{}
}

func TestGateCaddyfile(t *testing.T) {
	d := caddyfile.NewTestDispenser(`conv_gate 20254 {
		max_inflight 3
		hold off
		max_wait 2m
		age_after 45s
		remember 1h
	}`)
	var g Gate
	if err := g.UnmarshalCaddyfile(d); err != nil {
		t.Fatal(err)
	}
	if g.Pool != "20254" || g.MaxInflight != 3 || g.Hold != -1 ||
		time.Duration(g.MaxWait) != 2*time.Minute || time.Duration(g.AgeAfter) != 45*time.Second ||
		time.Duration(g.Remember) != time.Hour {
		t.Fatalf("%+v", g)
	}
	for _, bad := range []string{`conv_gate`, `conv_gate p { max_inflight 0 }`, `conv_gate p { remember off }`, `conv_gate p { bogus 1s }`} {
		var g Gate
		if g.UnmarshalCaddyfile(caddyfile.NewTestDispenser(bad)) == nil {
			t.Errorf("accepted %q", bad)
		}
	}
}
