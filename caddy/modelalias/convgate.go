package modelalias

import (
	"encoding/json"
	"errors"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/caddyserver/caddy/v2"
	"github.com/caddyserver/caddy/v2/caddyconfig/caddyfile"
	"github.com/caddyserver/caddy/v2/caddyconfig/httpcaddyfile"
	"github.com/caddyserver/caddy/v2/modules/caddyhttp"
)

// Defaults for conv_gate. A zero field in the JSON config means "default"; a
// negative one (Caddyfile "off") means the feature is disabled.
const (
	defaultMaxInflight = 3
	defaultHold        = 5 * time.Second
	defaultMaxWait     = 5 * time.Minute
	defaultAgeAfter    = 30 * time.Second
	defaultRemember    = 30 * time.Minute
)

// generationPaths are the endpoints that occupy the engine. Everything else
// (/v1/models, count_tokens, health, metrics) passes the gate untouched.
var generationPaths = []string{"/chat/completions", "/completions", "/messages", "/responses"}

func init() {
	caddy.RegisterModule(Gate{})
	caddy.RegisterModule(GateStatus{})
	httpcaddyfile.RegisterHandlerDirective("conv_gate", parseGate)
	httpcaddyfile.RegisterHandlerDirective("conv_gate_status", parseGateStatus)
}

// Gate caps how many generation requests one engine runs at once, and queues
// the rest so that a conversation already under way goes before one that is
// just starting. See pool for the scheduling and conversationKey for how a
// request is tied to its conversation.
//
// Every route that reaches the same engine names the same Pool, so the cap is
// per engine however many paths lead to it.
type Gate struct {
	Pool        string         `json:"pool"`
	MaxInflight int            `json:"max_inflight,omitempty"`
	Hold        caddy.Duration `json:"hold,omitempty"`
	MaxWait     caddy.Duration `json:"max_wait,omitempty"`
	AgeAfter    caddy.Duration `json:"age_after,omitempty"`
	Remember    caddy.Duration `json:"remember,omitempty"`

	pool    *pool
	maxWait time.Duration
}

func (Gate) CaddyModule() caddy.ModuleInfo {
	return caddy.ModuleInfo{
		ID:  "http.handlers.conv_gate",
		New: func() caddy.Module { return new(Gate) },
	}
}

func pick(v caddy.Duration, def time.Duration) time.Duration {
	if v == 0 {
		return def
	}
	return time.Duration(v)
}

func (g *Gate) Provision(caddy.Context) error {
	limit := g.MaxInflight
	if limit <= 0 {
		limit = defaultMaxInflight
	}
	g.maxWait = pick(g.MaxWait, defaultMaxWait)
	g.pool = getPool(g.Pool)
	g.pool.configure(limit,
		pick(g.Hold, defaultHold),
		pick(g.AgeAfter, defaultAgeAfter),
		pick(g.Remember, defaultRemember))
	return nil
}

func (g *Gate) ServeHTTP(w http.ResponseWriter, r *http.Request, next caddyhttp.Handler) error {
	if r.Method != http.MethodPost || !isGenerationPath(r.URL.Path) {
		return next.ServeHTTP(w, r)
	}

	var key string
	var cont bool
	if body, ok := bufferBody(r); ok {
		key, cont = conversationKey(body)
	}

	release, err := g.pool.acquire(r.Context(), key, cont, g.maxWait)
	if err != nil {
		if r.Context().Err() != nil {
			return nil // the client hung up while queued; nobody to answer
		}
		return writeBusy(w, g.maxWait)
	}
	// next returns only once the response, streamed or not, has been written
	// out or the client has gone, so the slot covers the whole generation.
	defer release()
	return next.ServeHTTP(w, r)
}

func isGenerationPath(p string) bool {
	p = strings.TrimSuffix(p, "/")
	for _, s := range generationPaths {
		if strings.HasSuffix(p, s) {
			return true
		}
	}
	return false
}

// writeBusy answers in a shape both SDK families understand: Anthropic reads
// type/error.type, OpenAI reads error.message/code. Both retry a 503.
func writeBusy(w http.ResponseWriter, waited time.Duration) error {
	body, _ := json.Marshal(map[string]any{
		"type": "error",
		"error": map[string]any{
			"type":    "overloaded_error",
			"message": "engine busy: no generation slot freed up within " + waited.String() + "; retry shortly",
			"code":    http.StatusServiceUnavailable,
		},
	})
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Retry-After", "5")
	w.Header().Set("Content-Length", strconv.Itoa(len(body)))
	w.WriteHeader(http.StatusServiceUnavailable)
	_, err := w.Write(body)
	return err
}

// UnmarshalCaddyfile parses
//
//	conv_gate <pool> {
//		max_inflight 3
//		hold         5s   | off
//		max_wait     5m   | off
//		age_after    30s  | off
//		remember     30m
//	}
func (g *Gate) UnmarshalCaddyfile(d *caddyfile.Dispenser) error {
	for d.Next() {
		if !d.Args(&g.Pool) {
			return d.ArgErr()
		}
		for d.NextBlock(0) {
			opt := d.Val()
			var val string
			if !d.Args(&val) {
				return d.ArgErr()
			}
			if opt == "max_inflight" {
				n, err := strconv.Atoi(val)
				if err != nil || n < 1 {
					return d.Errf("max_inflight must be a positive integer, got %q", val)
				}
				g.MaxInflight = n
				continue
			}
			dur, err := parseGateDuration(val, opt != "remember")
			if err != nil {
				return d.Errf("%s: %v", opt, err)
			}
			switch opt {
			case "hold":
				g.Hold = dur
			case "max_wait":
				g.MaxWait = dur
			case "age_after":
				g.AgeAfter = dur
			case "remember":
				g.Remember = dur
			default:
				return d.Errf("unknown conv_gate option %q", opt)
			}
		}
	}
	return nil
}

func parseGateDuration(s string, offOK bool) (caddy.Duration, error) {
	if offOK && (s == "off" || s == "0") {
		return -1, nil
	}
	v, err := caddy.ParseDuration(s)
	if err != nil {
		return 0, err
	}
	if v <= 0 {
		return 0, errNonPositive
	}
	return caddy.Duration(v), nil
}

var errNonPositive = errors.New("duration must be positive")

func parseGate(h httpcaddyfile.Helper) (caddyhttp.MiddlewareHandler, error) {
	var g Gate
	err := g.UnmarshalCaddyfile(h.Dispenser)
	return &g, err
}

// GateStatus answers with the state of every conv_gate pool as JSON.
type GateStatus struct{}

func (GateStatus) CaddyModule() caddy.ModuleInfo {
	return caddy.ModuleInfo{
		ID:  "http.handlers.conv_gate_status",
		New: func() caddy.Module { return new(GateStatus) },
	}
}

func (GateStatus) ServeHTTP(w http.ResponseWriter, _ *http.Request, _ caddyhttp.Handler) error {
	body, err := json.Marshal(map[string]any{"pools": snapshot()})
	if err != nil {
		return err
	}
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	_, err = w.Write(body)
	return err
}

func (*GateStatus) UnmarshalCaddyfile(d *caddyfile.Dispenser) error {
	for d.Next() {
		if d.NextArg() {
			return d.ArgErr()
		}
	}
	return nil
}

func parseGateStatus(h httpcaddyfile.Helper) (caddyhttp.MiddlewareHandler, error) {
	var s GateStatus
	err := s.UnmarshalCaddyfile(h.Dispenser)
	return s, err
}

var (
	_ caddyhttp.MiddlewareHandler = (*Gate)(nil)
	_ caddy.Provisioner           = (*Gate)(nil)
	_ caddyfile.Unmarshaler       = (*Gate)(nil)
	_ caddyhttp.MiddlewareHandler = GateStatus{}
)
