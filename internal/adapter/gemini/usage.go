package gemini

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"

	"github.com/elk-work/rein/internal/adapter"
	"github.com/elk-work/rein/internal/adapter/acp"
)

// Token usage over ACP. Gemini CLI 0.73.0 puts a turn's usage on its
// session/prompt result (`usage`, and the models in `_meta.quota`); 0.30.0
// puts nothing there, but keeps its own record of the session in the private
// home (.gemini/tmp/<project>/chats/session-*), each model call with its
// tokens and model, written as the call ends. So a turn's usage is the
// result's when it has one, else the record's calls not yet counted; and the
// record is read once more as the session ends, before the home is removed.

// tokens is Gemini's count for one model call or one turn. Input includes
// what came from Gemini's cache; Total holds thinking, and Google's tool-use
// prompt tokens, beyond Input and Output.
type tokens struct {
	Input  int64 `json:"input"`
	Output int64 `json:"output"`
	Cached int64 `json:"cached"`
	Total  int64 `json:"total"`
}

// usage splits the prompt into what was read fresh and what came from the
// cache, as Elk prices them. Thinking, billed at Gemini's output rate, is
// what the total holds beyond prompt and answer.
func (t tokens) usage(model string) adapter.Usage {
	return adapter.Usage{InputTokens: max(t.Input-t.Cached, 0), OutputTokens: t.Output, CacheReadTokens: t.Cached,
		ReasoningTokens: max(t.Total-t.Input-t.Output, 0), Model: model}
}

// onPromptResult reports a turn's usage: the result's, else the record's.
func (s *session) onPromptResult(as *acp.Session, res json.RawMessage) {
	var r struct {
		Usage *struct {
			InputTokens      int64 `json:"inputTokens"`
			OutputTokens     int64 `json:"outputTokens"`
			CachedReadTokens int64 `json:"cachedReadTokens"`
			TotalTokens      int64 `json:"totalTokens"`
		} `json:"usage"`
		Meta struct {
			Quota struct {
				ModelUsage []struct {
					Model string `json:"model"`
				} `json:"model_usage"`
			} `json:"quota"`
		} `json:"_meta"`
	}
	_ = json.Unmarshal(res, &r)
	if r.Usage == nil {
		s.recordedUsage(as)
		return
	}
	s.usageMu.Lock()
	s.fromResult = true
	s.usageMu.Unlock()
	for _, m := range r.Meta.Quota.ModelUsage {
		if m.Model != "" && m.Model != "auto" { // "auto" is the model router's own call
			as.SetModel(m.Model)
			break
		}
	}
	u := r.Usage
	as.AddUsage(tokens{Input: u.InputTokens, Output: u.OutputTokens, Cached: u.CachedReadTokens, Total: u.TotalTokens}.usage(""), res)
}

// onFinish counts what the record holds that no turn counted.
func (s *session) onFinish(as *acp.Session, _ error) {
	s.usageMu.Lock()
	fromResult := s.fromResult
	s.usageMu.Unlock()
	if !fromResult {
		s.recordedUsage(as)
	}
}

// recordedUsage counts each model call in the session's record not yet
// counted.
func (s *session) recordedUsage(as *acp.Session) {
	s.usageMu.Lock()
	defer s.usageMu.Unlock()
	for _, c := range chatCalls(s.home, as.ID()) {
		if s.counted[c.ID] {
			continue
		}
		s.counted[c.ID] = true
		if c.Model != "" {
			as.SetModel(c.Model)
		}
		as.AddUsage(c.Tokens.usage(c.Model), nil)
	}
}

// chatCall is one model call in Gemini CLI's record of a session.
type chatCall struct {
	ID     string  `json:"id"`
	Type   string  `json:"type"`
	Model  string  `json:"model"`
	Tokens *tokens `json:"tokens"`
}

// chatCalls reads session id's model calls from its record under home, in
// order, each once. 0.30.0 keeps a session as one JSON object; 0.73.0 as JSON
// lines, a header first, that rewrite a message by its id (the last wins).
// Another session's record in the same home is not read.
func chatCalls(home, id string) []chatCall {
	files, _ := filepath.Glob(filepath.Join(home, ".gemini", "tmp", "*", "chats", "session-*"))
	var order []string
	byID := map[string]chatCall{}
	for _, f := range files {
		raw, err := os.ReadFile(f)
		if err != nil {
			continue
		}
		var whole struct {
			SessionID string     `json:"sessionId"`
			Messages  []chatCall `json:"messages"`
		}
		var calls []chatCall
		if json.Unmarshal(raw, &whole) == nil {
			calls = whole.Messages
		} else { // JSON lines
			lines := bytes.Split(raw, []byte("\n"))
			_ = json.Unmarshal(lines[0], &whole)
			for _, l := range lines[1:] {
				var c chatCall
				if json.Unmarshal(l, &c) == nil {
					calls = append(calls, c)
				}
			}
		}
		if whole.SessionID != id {
			continue
		}
		for _, c := range calls {
			if c.Type != "gemini" || c.ID == "" || c.Tokens == nil {
				continue
			}
			if _, seen := byID[c.ID]; !seen {
				order = append(order, c.ID)
			}
			byID[c.ID] = c
		}
	}
	out := make([]chatCall, 0, len(order))
	for _, id := range order {
		out = append(out, byID[id])
	}
	return out
}
