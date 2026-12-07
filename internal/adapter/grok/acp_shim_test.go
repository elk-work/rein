package grok

import (
	"encoding/json"

	"github.com/elk-work/rein/internal/adapter/acp"
)

// wireMessage is the replay peer's frame, under the name the tests were
// written against before the client moved to internal/adapter/acp.
type wireMessage struct {
	JSONRPC string          `json:"jsonrpc,omitempty"`
	ID      json.RawMessage `json:"id,omitempty"`
	Method  string          `json:"method,omitempty"`
	Params  json.RawMessage `json:"params,omitempty"`
	Result  json.RawMessage `json:"result,omitempty"`
	Error   *acp.RPCError   `json:"error,omitempty"`
}

func (m *wireMessage) isRequest() bool      { return m.Method != "" && len(m.ID) > 0 }
func (m *wireMessage) isNotification() bool { return m.Method != "" && len(m.ID) == 0 }
