package modelalias

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
)

// promptAnchorBytes is how much of a legacy completions prompt stands for the
// conversation. Those requests carry one flat string, so the only thing two
// turns of one conversation reliably share is how that string begins.
const promptAnchorBytes = 4096

// conversationKey works out which conversation a generation request belongs
// to, without the client having to say so.
//
// Every turn of a chat resends the whole history, so the system prompt and the
// first user message are the same on turn 1 and turn 40, and differ between
// two conversations. Their hash is the key. cont reports what the body proves
// by itself: a request that already holds an assistant turn or a tool result
// continues an earlier one, whether or not this proxy saw that earlier one.
//
// key is "" when the body has nothing to anchor on; such a request is queued
// as new and never holds a slot after it ends.
func conversationKey(body []byte) (key string, cont bool) {
	var req struct {
		System             json.RawMessage   `json:"system"`       // Anthropic
		Instructions       json.RawMessage   `json:"instructions"` // OpenAI responses
		Messages           []json.RawMessage `json:"messages"`     // chat, Anthropic
		Input              json.RawMessage   `json:"input"`        // OpenAI responses
		Prompt             json.RawMessage   `json:"prompt"`       // legacy completions
		PreviousResponseID string            `json:"previous_response_id"`
	}
	if json.Unmarshal(body, &req) != nil {
		return "", false
	}

	h := sha256.New()
	part := func(raw json.RawMessage) {
		h.Write(canonical(raw))
		h.Write([]byte{0})
	}
	part(req.System)
	part(req.Instructions)

	anchored := false
	switch {
	case len(req.Messages) > 0:
		anchored, cont = anchorTurns(req.Messages, part)

	case len(req.Input) > 0:
		var items []json.RawMessage
		if json.Unmarshal(req.Input, &items) == nil {
			anchored, cont = anchorTurns(items, part)
		} else {
			part(req.Input) // a bare string: a one-shot request
			anchored = true
		}
		if req.PreviousResponseID != "" {
			// The history lives on the server, so input holds only the newest
			// turn and would give every turn a different key. It is still,
			// by definition, a continuation.
			return "", true
		}

	case len(req.Prompt) > 0:
		var s string
		if json.Unmarshal(req.Prompt, &s) == nil {
			if len(s) > promptAnchorBytes {
				s = s[:promptAnchorBytes]
			}
			h.Write([]byte(s))
			anchored = true
		}
	}

	if !anchored {
		return "", cont
	}
	return hex.EncodeToString(h.Sum(nil)[:12]), cont
}

// anchorTurns feeds the leading system/developer turns and the first user
// turn to part, and reports whether it found that user turn and whether any
// turn shows the conversation is already under way.
func anchorTurns(turns []json.RawMessage, part func(json.RawMessage)) (anchored, cont bool) {
	for _, raw := range turns {
		var t struct {
			Role    string          `json:"role"`
			Type    string          `json:"type"`
			Content json.RawMessage `json:"content"`
		}
		if json.Unmarshal(raw, &t) != nil {
			continue
		}
		switch {
		case t.Role == "assistant" || t.Role == "tool":
			cont = true
		case t.Type == "function_call" || t.Type == "function_call_output" || t.Type == "reasoning":
			cont = true // responses-API items that only follow a model turn
		}
		if anchored {
			continue
		}
		switch t.Role {
		case "system", "developer":
			part(t.Content)
		case "user":
			part(t.Content)
			anchored = true
		}
	}
	return anchored, cont
}

// canonical returns raw re-encoded with sorted keys and every cache_control
// marker removed. Clients that use prompt caching (Claude Code among them)
// move that marker from turn to turn; left in, it would change the key of a
// conversation that has not changed.
func canonical(raw json.RawMessage) []byte {
	if len(raw) == 0 {
		return nil
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	var v any
	if dec.Decode(&v) != nil {
		return raw
	}
	out, err := json.Marshal(stripCacheControl(v))
	if err != nil {
		return raw
	}
	return out
}

func stripCacheControl(v any) any {
	switch t := v.(type) {
	case map[string]any:
		delete(t, "cache_control")
		for k, c := range t {
			t[k] = stripCacheControl(c)
		}
	case []any:
		for i, c := range t {
			t[i] = stripCacheControl(c)
		}
	}
	return v
}
