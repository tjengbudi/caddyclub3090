package modelalias

import (
	"context"
	"errors"
	"sort"
	"sync"
	"time"
)

// errQueueTimeout is returned when a request waited max_wait without a slot.
var errQueueTimeout = errors.New("conv_gate: no slot within max_wait")

// pool is the slot budget of one engine.
//
// A slot is in flight (a request is being generated), reserved, or free.
//
// A reservation is left behind when a turn of a conversation that has already
// proved to be multi-turn ends: its next turn is expected within hold (an agent
// is running a tool), and that turn takes the slot back without queueing.
// One-shot requests leave nothing behind.
//
// Waiting requests fall into two classes. Urgent ones (continuations, and new
// conversations that have waited age_after) go first, oldest first, and may
// take a reserved slot when no free one is left. New conversations go after,
// and only into a free slot: a reservation exists to keep exactly them out.
type pool struct {
	mu sync.Mutex

	limit    int
	hold     time.Duration // reservation after a turn ends; <= 0 disables
	ageAfter time.Duration // promote a waiting new conversation; <= 0 never
	remember time.Duration // how long a conversation key counts as known

	inflight int
	reserved map[string]*reservation
	waiters  []*waiter // arrival order
	seen     map[string]time.Time
	swept    time.Time

	served, queued, timedOut, handoffs uint64
}

type reservation struct {
	timer *time.Timer
	until time.Time
}

type waiter struct {
	key     string
	cont    bool
	since   time.Time
	ready   chan struct{}
	granted bool
}

// pools outlive any one config: Caddy re-provisions handlers on every reload,
// and requests still running under the old config must give their slot back
// to the same pool the new config draws from.
var (
	poolsMu sync.Mutex
	pools   = map[string]*pool{}
)

func getPool(name string) *pool {
	poolsMu.Lock()
	defer poolsMu.Unlock()
	p, ok := pools[name]
	if !ok {
		p = &pool{reserved: map[string]*reservation{}, seen: map[string]time.Time{}}
		pools[name] = p
	}
	return p
}

func (p *pool) configure(limit int, hold, ageAfter, remember time.Duration) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.limit, p.hold, p.ageAfter, p.remember = limit, hold, ageAfter, remember
	p.dispatch(time.Now()) // a raised limit frees slots for whoever is waiting
}

// idle is how many slots are not generating; free is how many of those are
// not reserved either.
func (p *pool) idle() int { return p.limit - p.inflight }
func (p *pool) free() int { return p.idle() - len(p.reserved) }

// acquire blocks until the request may go to the engine, and returns the
// function that gives the slot back. cont is what the body itself proved; a
// key this pool has seen recently makes the request a continuation too.
func (p *pool) acquire(ctx context.Context, key string, cont bool, maxWait time.Duration) (func(), error) {
	p.mu.Lock()
	now := time.Now()
	if key != "" {
		if last, ok := p.seen[key]; ok && now.Sub(last) < p.remember {
			cont = true
		}
		p.seen[key] = now
		p.sweep(now)

		if r, ok := p.reserved[key]; ok {
			// This conversation's own slot, held since its last turn ended.
			r.timer.Stop()
			delete(p.reserved, key)
			p.inflight++
			p.served++
			p.handoffs++
			p.mu.Unlock()
			return p.releaser(key, cont), nil
		}
	}

	w := &waiter{key: key, cont: cont, since: now, ready: make(chan struct{})}
	p.waiters = append(p.waiters, w)
	p.dispatch(now)
	if w.granted {
		p.mu.Unlock()
		return p.releaser(key, cont), nil
	}
	p.queued++
	p.mu.Unlock()

	var expired <-chan time.Time
	if maxWait > 0 {
		t := time.NewTimer(maxWait)
		defer t.Stop()
		expired = t.C
	}

	var err error
	select {
	case <-w.ready:
		return p.releaser(key, cont), nil
	case <-ctx.Done():
		err = ctx.Err()
	case <-expired:
		err = errQueueTimeout
	}

	p.mu.Lock()
	if w.granted {
		// Granted in the same instant we gave up.
		p.mu.Unlock()
		if ctx.Err() != nil {
			p.releaser("", false)() // client is gone: hand the slot straight on
			return nil, err
		}
		return p.releaser(key, cont), nil
	}
	p.removeWaiter(w)
	if err == errQueueTimeout {
		p.timedOut++
	}
	p.mu.Unlock()
	return nil, err
}

// releaser returns a once-only function that ends a request's use of its
// slot. A multi-turn conversation passes the slot to its own next turn: at
// once if that turn is already queued, otherwise as a reservation.
func (p *pool) releaser(key string, cont bool) func() {
	var once sync.Once
	return func() {
		once.Do(func() {
			p.mu.Lock()
			defer p.mu.Unlock()
			p.inflight--
			if key != "" && cont && p.hold > 0 {
				p.reserve(key)
			}
			p.dispatch(time.Now())
		})
	}
}

// reserve keeps a slot for key. Called with p.mu held.
func (p *pool) reserve(key string) {
	for _, w := range p.waiters {
		if w.key == key {
			p.removeWaiter(w)
			p.grant(w)
			p.handoffs++
			return
		}
	}
	until := time.Now().Add(p.hold)
	if r, ok := p.reserved[key]; ok {
		// Two turns of one conversation overlapped; one reservation is enough.
		r.timer.Reset(p.hold)
		r.until = until
		return
	}
	r := &reservation{until: until}
	r.timer = time.AfterFunc(p.hold, func() {
		p.mu.Lock()
		defer p.mu.Unlock()
		if p.reserved[key] == r {
			delete(p.reserved, key)
			p.dispatch(time.Now())
		}
	})
	p.reserved[key] = r
}

// dispatch hands out every slot it can. Called with p.mu held.
func (p *pool) dispatch(now time.Time) {
	for len(p.waiters) > 0 && p.idle() > 0 {
		w := p.waiters[0]
		for _, x := range p.waiters {
			if p.urgent(x, now) {
				w = x
				break
			}
		}
		if p.free() <= 0 {
			if !p.urgent(w, now) {
				return // only reserved slots left, and they are not for new conversations
			}
			p.dropSoonestReservation()
		}
		p.removeWaiter(w)
		p.grant(w)
	}
}

// dropSoonestReservation gives up the reservation closest to lapsing anyway.
// Its conversation's next turn, when it comes, still queues as urgent.
func (p *pool) dropSoonestReservation() {
	var key string
	var soonest *reservation
	for k, r := range p.reserved {
		if soonest == nil || r.until.Before(soonest.until) {
			key, soonest = k, r
		}
	}
	if soonest != nil {
		soonest.timer.Stop()
		delete(p.reserved, key)
	}
}

// urgent reports whether w belongs in the front class: a continuation, or a
// new conversation that has waited long enough.
func (p *pool) urgent(w *waiter, now time.Time) bool {
	return w.cont || (p.ageAfter > 0 && now.Sub(w.since) >= p.ageAfter)
}

func (p *pool) removeWaiter(w *waiter) {
	for i, x := range p.waiters {
		if x == w {
			p.waiters = append(p.waiters[:i], p.waiters[i+1:]...)
			return
		}
	}
}

func (p *pool) grant(w *waiter) {
	w.granted = true
	p.inflight++
	p.served++
	close(w.ready)
}

// sweep forgets conversations idle longer than remember. Called with p.mu held.
func (p *pool) sweep(now time.Time) {
	if now.Sub(p.swept) < p.remember/4 && len(p.seen) < 10000 {
		return
	}
	for k, t := range p.seen {
		if now.Sub(t) >= p.remember {
			delete(p.seen, k)
		}
	}
	p.swept = now
}

// poolStats is one pool as /_gate reports it.
type poolStats struct {
	Pool          string `json:"pool"`
	Limit         int    `json:"limit"`
	Inflight      int    `json:"inflight"`
	Reserved      int    `json:"reserved"`
	WaitingFront  int    `json:"waiting_priority"`
	WaitingNew    int    `json:"waiting_new"`
	Conversations int    `json:"conversations_known"`
	Served        uint64 `json:"served"`
	Queued        uint64 `json:"queued"`
	Handoffs      uint64 `json:"slot_handoffs"`
	TimedOut      uint64 `json:"timed_out"`
}

func snapshot() []poolStats {
	poolsMu.Lock()
	names := make([]string, 0, len(pools))
	for n := range pools {
		names = append(names, n)
	}
	poolsMu.Unlock()
	sort.Strings(names)

	out := make([]poolStats, 0, len(names))
	for _, n := range names {
		p := getPool(n)
		p.mu.Lock()
		now := time.Now()
		s := poolStats{
			Pool: n, Limit: p.limit, Inflight: p.inflight, Reserved: len(p.reserved),
			Served: p.served, Queued: p.queued, Handoffs: p.handoffs, TimedOut: p.timedOut,
		}
		for _, w := range p.waiters {
			if p.urgent(w, now) {
				s.WaitingFront++
			} else {
				s.WaitingNew++
			}
		}
		for _, t := range p.seen {
			if now.Sub(t) < p.remember {
				s.Conversations++
			}
		}
		p.mu.Unlock()
		out = append(out, s)
	}
	return out
}
