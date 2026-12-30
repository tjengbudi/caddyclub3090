// Package modelalias is a Caddy HTTP middleware that makes one stable model
// name work against an OpenAI/Anthropic-compatible backend whose real model
// name keeps changing.
//
// Four things happen here:
//
//   - a request whose top-level JSON "model" field equals the configured alias
//     gets that field swapped for the backend's real served-model-name;
//   - a request naming a reasoning effort listed in effort_map gets that effort
//     replaced, whichever dialect it arrived in (see effortFields);
//   - a generation request that names no steering vector gets the configured
//     one (QEngine's top-level "steering" field);
//   - a GET .../v1/models response gets the alias inserted into its data array,
//     so clients that validate against the model list accept it.
//
// Everything else is passed through byte-for-byte. In particular only the
// /v1/models response is ever buffered, so streaming (SSE) completions are
// untouched.
package modelalias

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"strconv"
	"strings"

	"github.com/caddyserver/caddy/v2"
	"github.com/caddyserver/caddy/v2/caddyconfig/caddyfile"
	"github.com/caddyserver/caddy/v2/caddyconfig/httpcaddyfile"
	"github.com/caddyserver/caddy/v2/modules/caddyhttp"
)

// maxBody caps how much of a request we are willing to hold in memory to
// rewrite. Anything larger is proxied untouched rather than buffered.
const maxBody = 32 << 20

func init() {
	caddy.RegisterModule(Middleware{})
	httpcaddyfile.RegisterHandlerDirective("model_alias", parseCaddyfile)
}

// Middleware swaps Alias for Target in the request body's "model" field.
type Middleware struct {
	// Alias is the stable name clients send, e.g. "club3090".
	Alias string `json:"alias,omitempty"`
	// Target is the backend's real served-model-name.
	Target string `json:"target,omitempty"`
	// ExposeAlias adds the alias to /v1/models responses.
	ExposeAlias bool `json:"expose_alias,omitempty"`
	// EffortMap replaces a requested reasoning effort, e.g. "high" -> "xhigh".
	EffortMap map[string]string `json:"effort_map,omitempty"`
	// Steering is the QEngine steering vector for generation requests that
	// carry neither "steering" nor its alias "ablate".
	Steering string `json:"steering,omitempty"`
}

// effortFields lists where each dialect carries the reasoning effort. An empty
// parent means the top level of the request.
var effortFields = []struct{ parent, key string }{
	{"", "reasoning_effort"},                     // OpenAI chat completions
	{"reasoning", "effort"},                      // OpenAI responses
	{"output_config", "effort"},                  // Anthropic messages
	{"chat_template_kwargs", "reasoning_effort"}, // vLLM / SGLang extra body
}

func (Middleware) CaddyModule() caddy.ModuleInfo {
	return caddy.ModuleInfo{
		ID:  "http.handlers.model_alias",
		New: func() caddy.Module { return new(Middleware) },
	}
}

func (m *Middleware) ServeHTTP(w http.ResponseWriter, r *http.Request, next caddyhttp.Handler) error {
	m.rewriteRequest(r)

	if m.ExposeAlias && m.Alias != "" && r.Method == http.MethodGet && isModelsPath(r.URL.Path) {
		// Ask the backend for plain text so the JSON is injectable; without
		// this a gzip-capable client would leave us with compressed bytes.
		r.Header.Del("Accept-Encoding")
		return m.serveModels(w, r, next)
	}
	return next.ServeHTTP(w, r)
}

func isModelsPath(p string) bool {
	return strings.HasSuffix(strings.TrimSuffix(p, "/"), "/v1/models")
}

// rewriteRequest replaces the alias in the request body. Every failure path
// leaves the request exactly as it arrived — this proxy must never be the
// reason a call breaks.
func (m *Middleware) rewriteRequest(r *http.Request) {
	steer := m.Steering != "" && r.Method == http.MethodPost && isGenerationPath(r.URL.Path)
	if (m.Alias == "" || m.Target == "") && len(m.EffortMap) == 0 && !steer {
		return
	}
	body, ok := bufferBody(r)
	if !ok {
		return
	}

	newBody, changed := m.swap(body, steer)
	if !changed {
		return
	}

	r.Body = io.NopCloser(bytes.NewReader(newBody))
	r.ContentLength = int64(len(newBody))
	r.Header.Set("Content-Length", strconv.Itoa(len(newBody)))
	r.TransferEncoding = nil
}

// bufferBody reads a JSON request body into memory and puts an identical copy
// back on r, so the next handler sees exactly what arrived. It returns false,
// with the body still intact, when there is no body, it is not JSON, or it is
// too big to hold.
func bufferBody(r *http.Request) ([]byte, bool) {
	if r.Body == nil || r.Body == http.NoBody || r.ContentLength > maxBody {
		return nil, false
	}
	if ct := r.Header.Get("Content-Type"); ct != "" && !strings.Contains(strings.ToLower(ct), "json") {
		return nil, false
	}

	body, err := io.ReadAll(io.LimitReader(r.Body, maxBody+1))
	if err != nil || len(body) > maxBody {
		// Put back whatever we consumed and stay out of the way.
		r.Body = struct {
			io.Reader
			io.Closer
		}{io.MultiReader(bytes.NewReader(body), r.Body), r.Body}
		return nil, false
	}
	r.Body.Close()
	r.Body = io.NopCloser(bytes.NewReader(body))
	return body, true
}

// swap returns the body with "model" retargeted, the effort remapped and, when
// steer is set, the default steering vector added, and whether any changed.
func (m *Middleware) swap(body []byte, steer bool) ([]byte, bool) {
	if trimmed := bytes.TrimLeft(body, " \t\r\n"); len(trimmed) == 0 || trimmed[0] != '{' {
		return nil, false
	}
	// RawMessage keeps every other field byte-identical.
	var obj map[string]json.RawMessage
	if json.Unmarshal(body, &obj) != nil {
		return nil, false
	}
	changed := m.swapModel(obj)
	if m.remapEffort(obj) {
		changed = true
	}
	if steer && m.addSteering(obj) {
		changed = true
	}
	if !changed {
		return nil, false
	}
	out, err := json.Marshal(obj)
	if err != nil {
		return nil, false
	}
	return out, true
}

// swapModel retargets "model" when it names the alias.
func (m *Middleware) swapModel(obj map[string]json.RawMessage) bool {
	if m.Alias == "" || m.Target == "" {
		return false
	}
	raw, ok := obj["model"]
	if !ok {
		return false
	}
	var name string
	if json.Unmarshal(raw, &name) != nil || name != m.Alias {
		return false
	}
	repl, err := json.Marshal(m.Target)
	if err != nil {
		return false
	}
	obj["model"] = repl
	return true
}

// addSteering names the default vector unless the client made its own choice:
// "steering": false, another vector, or the "ablate" alias all win.
func (m *Middleware) addSteering(obj map[string]json.RawMessage) bool {
	for _, key := range []string{"steering", "ablate"} {
		if _, ok := obj[key]; ok {
			return false
		}
	}
	name, err := json.Marshal(m.Steering)
	if err != nil {
		return false
	}
	obj["steering"] = name
	return true
}

// remapEffort applies EffortMap to every field in effortFields.
func (m *Middleware) remapEffort(obj map[string]json.RawMessage) bool {
	if len(m.EffortMap) == 0 {
		return false
	}
	changed := false
	for _, f := range effortFields {
		if f.parent == "" {
			if m.remapField(obj, f.key) {
				changed = true
			}
			continue
		}
		raw, ok := obj[f.parent]
		if !ok {
			continue
		}
		var sub map[string]json.RawMessage
		if json.Unmarshal(raw, &sub) != nil || !m.remapField(sub, f.key) {
			continue
		}
		out, err := json.Marshal(sub)
		if err != nil {
			continue
		}
		obj[f.parent] = out
		changed = true
	}
	return changed
}

// remapField replaces obj[key] when it is a string listed in EffortMap.
func (m *Middleware) remapField(obj map[string]json.RawMessage, key string) bool {
	raw, ok := obj[key]
	if !ok {
		return false
	}
	var effort string
	if json.Unmarshal(raw, &effort) != nil {
		return false
	}
	to, ok := m.EffortMap[effort]
	if !ok {
		return false
	}
	repl, err := json.Marshal(to)
	if err != nil {
		return false
	}
	obj[key] = repl
	return true
}

// serveModels buffers the model list so the alias can be added to it.
func (m *Middleware) serveModels(w http.ResponseWriter, r *http.Request, next caddyhttp.Handler) error {
	buf := new(bytes.Buffer)
	rec := caddyhttp.NewResponseRecorder(w, buf, func(status int, header http.Header) bool {
		return status == http.StatusOK &&
			strings.Contains(strings.ToLower(header.Get("Content-Type")), "json")
	})

	if err := next.ServeHTTP(rec, r); err != nil {
		return err
	}
	if !rec.Buffered() {
		return nil // not JSON / not 200: already streamed straight through
	}

	out := buf.Bytes()
	if injected, ok := m.inject(out); ok {
		out = injected
	}

	rec.Header().Set("Content-Length", strconv.Itoa(len(out)))
	rec.Header().Del("Content-Encoding")
	w.WriteHeader(rec.Status())
	_, err := w.Write(out)
	return err
}

// inject prepends the alias entry to the model list.
func (m *Middleware) inject(body []byte) ([]byte, bool) {
	var doc map[string]json.RawMessage
	if json.Unmarshal(body, &doc) != nil {
		return nil, false
	}
	rawData, ok := doc["data"]
	if !ok {
		return nil, false
	}
	var items []json.RawMessage
	if json.Unmarshal(rawData, &items) != nil {
		return nil, false
	}

	// root is the entry the alias stands for. Everything the alias reports —
	// max_model_len above all — is inherited from it, so a client that sizes
	// its context window off the model list gets the real number instead of a
	// missing field.
	var root json.RawMessage
	for _, it := range items {
		var probe struct {
			ID string `json:"id"`
		}
		if json.Unmarshal(it, &probe) != nil {
			continue
		}
		if probe.ID == m.Alias {
			return nil, false // already listed
		}
		if probe.ID == m.Target && root == nil {
			root = it
		}
	}
	if root == nil && len(items) > 0 {
		root = items[0]
	}

	entry, err := m.aliasEntry(root)
	if err != nil {
		return nil, false
	}
	merged, err := json.Marshal(append([]json.RawMessage{entry}, items...))
	if err != nil {
		return nil, false
	}
	doc["data"] = merged
	out, err := json.Marshal(doc)
	if err != nil {
		return nil, false
	}
	return out, true
}

// aliasEntry clones the root model entry under the alias name. Cloning rather
// than hand-building the object means every field the backend advertises —
// max_model_len, permission, created, and whatever a future engine adds —
// stays true for the alias without this code having to know about it.
func (m *Middleware) aliasEntry(root json.RawMessage) (json.RawMessage, error) {
	obj := map[string]json.RawMessage{}
	if len(root) > 0 {
		if json.Unmarshal(root, &obj) != nil {
			obj = map[string]json.RawMessage{}
		}
	}
	if len(obj) == 0 { // no usable root: fall back to a minimal entry
		obj["object"] = json.RawMessage(`"model"`)
		obj["created"] = json.RawMessage(`0`)
	}

	id, err := json.Marshal(m.Alias)
	if err != nil {
		return nil, err
	}
	obj["id"] = id

	// Marks the entry as synthetic; nothing functional keys off owned_by.
	obj["owned_by"] = json.RawMessage(`"club3090-proxy"`)

	// vLLM's "root" is the model path, which the clone already carries. Only
	// backends that omit it get the served name as a stand-in.
	if _, ok := obj["root"]; !ok {
		target, err := json.Marshal(m.Target)
		if err != nil {
			return nil, err
		}
		obj["root"] = target
	}

	return json.Marshal(obj)
}

func (m *Middleware) UnmarshalCaddyfile(d *caddyfile.Dispenser) error {
	for d.Next() {
		for d.NextBlock(0) {
			switch d.Val() {
			case "alias":
				if !d.Args(&m.Alias) {
					return d.ArgErr()
				}
			case "target":
				if !d.Args(&m.Target) {
					return d.ArgErr()
				}
			case "expose_alias":
				m.ExposeAlias = true
			case "effort_map":
				var from, to string
				if !d.Args(&from, &to) {
					return d.ArgErr()
				}
				if m.EffortMap == nil {
					m.EffortMap = map[string]string{}
				}
				m.EffortMap[from] = to
			case "steering":
				if !d.Args(&m.Steering) {
					return d.ArgErr()
				}
			default:
				return d.Errf("unknown model_alias option %q", d.Val())
			}
		}
	}
	return nil
}

func parseCaddyfile(h httpcaddyfile.Helper) (caddyhttp.MiddlewareHandler, error) {
	var m Middleware
	err := m.UnmarshalCaddyfile(h.Dispenser)
	return &m, err
}

var (
	_ caddyhttp.MiddlewareHandler = (*Middleware)(nil)
	_ caddyfile.Unmarshaler       = (*Middleware)(nil)
)
