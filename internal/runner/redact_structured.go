package runner

import (
	"bytes"
	"encoding/json"

	"github.com/elk-work/rein/internal/elk"
	"github.com/elk-work/rein/internal/secretenv"
)

// Redact decoded strings, including map keys, before encoding again. Doing
// this at outbound boundaries covers paths, models and future string fields,
// including secrets whose quotes or newlines were escaped by JSON.
func redactStructured[T any](qr *queueRunner, value T) T {
	return redactWith(qr.redact.Load(), value)
}

func redactWith[T any](red *secretenv.Redactor, value T) T {
	if red.Empty() {
		return value
	}
	var zero T
	b, err := json.Marshal(value)
	if err != nil {
		return zero
	} // fail closed
	dec := json.NewDecoder(bytes.NewReader(b))
	dec.UseNumber()
	var tree any
	if dec.Decode(&tree) != nil {
		return zero
	}
	var walk func(any) any
	walk = func(v any) any {
		switch x := v.(type) {
		case string:
			return red.String(x)
		case map[string]any:
			out := make(map[string]any, len(x))
			for k, v := range x {
				out[red.String(k)] = walk(v)
			}
			return out
		case []any:
			for i, v := range x {
				x[i] = walk(v)
			}
		}
		return v
	}
	b, err = json.Marshal(walk(tree))
	if err != nil {
		return zero
	}
	var out T
	if json.Unmarshal(b, &out) != nil {
		return zero
	}
	return out
}

// redactString passes s through each redactor in turn; nil ones are skipped.
func redactString(s string, reds []*secretenv.Redactor) string {
	for _, red := range reds {
		s = red.String(s)
	}
	return s
}

// redactReading redacts a session reading with every redactor given. A
// reading that cannot be redacted is reduced to its state, never sent raw:
// [queueRunner.sessionReading] promises a reading, and the state alone
// carries no secret.
func redactReading(s *elk.SessionReading, reds []*secretenv.Redactor) *elk.SessionReading {
	if s == nil {
		return nil
	}
	out := s
	for _, red := range reds {
		if out = redactWith(red, out); out == nil {
			return &elk.SessionReading{State: s.State}
		}
	}
	return out
}
