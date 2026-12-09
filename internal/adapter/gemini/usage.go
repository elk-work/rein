package gemini

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"

	"github.com/elk-work/rein/internal/adapter"
	"github.com/elk-work/rein/internal/adapter/acp"
)

// Token usage over ACP comes from Gemini CLI's own record of the session in
// the private home (.gemini/tmp/<project>/chats/session-*), each model call
// with its tokens and model, written as the call ends. 0.73.0 also puts a
// turn's usage on its session/prompt result, but without the thinking tokens
// (probed); 0.30.0 puts none there. So a turn's usage is the record's calls
// not yet counted, read at each turn's end and once more as the session ends,
// before the home is removed.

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

func (s *session) onPromptResult(as *acp.Session, _ json.RawMessage) { s.recordedUsage(as) }
func (s *session) onFinish(as *acp.Session, _ error)                 { s.recordedUsage(as) }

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
