// Package acp is the vendor-neutral Agent Client Protocol client the grok and
// opencode adapters share: newline-delimited JSON-RPC 2.0 over a child's stdio.
package acp

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"sync"
)

// A newline-delimited JSON-RPC 2.0 peer, which is what ACP is: "JSON-RPC over
// stdio", and what `grok agent stdio` and `opencode acp` speak. One JSON object per line, in
// both directions.
//
// Grok does send `"jsonrpc": "2.0"` on its frames — unlike Codex, which omits
// it — but this decoder ignores the member anyway. Validating it would buy
// nothing and would make the client fragile against exactly the sort of
// omission the other vendor already ships.
//
// The discriminator is the same one the Codex adapter uses and for the same
// reason: a frame carrying `method` is a request or a notification; one without
// is a response, and only then does its id mean *our* id. ACP allows both sides
// to originate requests, so the id spaces are independent.

// RPCError is a JSON-RPC error: the agent's refusal of a request.
type RPCError struct {
	Code    int             `json:"code"`
	Message string          `json:"message"`
	Data    json.RawMessage `json:"data,omitempty"`
}

func (e *RPCError) Error() string {
	if len(e.Data) > 0 {
		return fmt.Sprintf("acp: rpc error %d: %s: %s", e.Code, e.Message, e.Data)
	}
	return fmt.Sprintf("acp: rpc error %d: %s", e.Code, e.Message)
}

const (
	CodeMethodNotFound = -32601
	CodeRequestFailed  = -32000
)

type Message struct {
	JSONRPC string          `json:"jsonrpc,omitempty"`
	ID      json.RawMessage `json:"id,omitempty"`
	Method  string          `json:"method,omitempty"`
	Params  json.RawMessage `json:"params,omitempty"`
	Result  json.RawMessage `json:"result,omitempty"`
	Error   *RPCError       `json:"error,omitempty"`
}

func (m *Message) IsRequest() bool      { return m.Method != "" && len(m.ID) > 0 }
func (m *Message) IsNotification() bool { return m.Method != "" && len(m.ID) == 0 }

// Handler takes the frames the read loop cannot route itself. Both run on the
// read goroutine, in order, so an implementation that blocks stalls the
// stream — which is the back-pressure a run loop that stops reading is meant
// to apply to the agent it is watching.
type Handler interface {
	OnNotification(method string, params json.RawMessage)
	OnRequest(id json.RawMessage, method string, params json.RawMessage)
}

type Conn struct {
	w io.WriteCloser

	writeMu sync.Mutex
	enc     *json.Encoder

	dec *json.Decoder

	mu      sync.Mutex
	nextID  int64
	pending map[int64]chan Message
	closed  bool
	closErr error
}

func NewConn(r io.Reader, w io.WriteCloser) *Conn {
	return &Conn{
		w:       w,
		enc:     json.NewEncoder(w),
		dec:     json.NewDecoder(r),
		nextID:  1,
		pending: map[int64]chan Message{},
	}
}

func (c *Conn) Serve(h Handler) error {
	for {
		var m Message
		if err := c.dec.Decode(&m); err != nil {
			if errors.Is(err, io.EOF) {
				err = nil
			}
			c.shutdown(err)
			return err
		}
		switch {
		case m.IsRequest():
			h.OnRequest(m.ID, m.Method, m.Params)
		case m.IsNotification():
			h.OnNotification(m.Method, m.Params)
		default:
			c.deliver(m)
		}
	}
}

func (c *Conn) deliver(m Message) {
	var id int64
	if err := json.Unmarshal(m.ID, &id); err != nil {
		return
	}
	c.mu.Lock()
	ch, ok := c.pending[id]
	delete(c.pending, id)
	c.mu.Unlock()
	if ok {
		ch <- m
	}
}

// call sends a request and blocks for the answer. `session/prompt` is one of
// these and it runs for the whole turn, which is why the read loop must never
// be the thing waiting on it.
func (c *Conn) Call(ctx context.Context, method string, params, result any) error {
	c.mu.Lock()
	if c.closed {
		err := c.closErr
		c.mu.Unlock()
		if err == nil {
			err = ErrClosed
		}
		return err
	}
	id := c.nextID
	c.nextID++
	ch := make(chan Message, 1)
	c.pending[id] = ch
	c.mu.Unlock()

	raw, err := marshalParams(params)
	if err != nil {
		c.forget(id)
		return err
	}
	if err := c.write(Message{JSONRPC: "2.0", ID: json.RawMessage(fmt.Sprintf("%d", id)),
		Method: method, Params: raw}); err != nil {
		c.forget(id)
		return err
	}

	select {
	case <-ctx.Done():
		c.forget(id)
		return fmt.Errorf("acp: %s: %w", method, ctx.Err())
	case m := <-ch:
		if m.Error != nil {
			return fmt.Errorf("acp: %s: %w", method, m.Error)
		}
		if result == nil || len(m.Result) == 0 {
			return nil
		}
		if err := json.Unmarshal(m.Result, result); err != nil {
			return fmt.Errorf("acp: %s: decoding result: %w", method, err)
		}
		return nil
	}
}

func (c *Conn) Notify(method string, params any) error {
	raw, err := marshalParams(params)
	if err != nil {
		return err
	}
	return c.write(Message{JSONRPC: "2.0", Method: method, Params: raw})
}

func (c *Conn) Reply(id json.RawMessage, result any) error {
	raw, err := json.Marshal(result)
	if err != nil {
		return err
	}
	return c.write(Message{JSONRPC: "2.0", ID: id, Result: raw})
}

// replyError declines an agent request. Declining is a real answer: an
// unanswered request leaves the turn waiting forever.
func (c *Conn) ReplyError(id json.RawMessage, code int, msg string) error {
	return c.write(Message{JSONRPC: "2.0", ID: id, Error: &RPCError{Code: code, Message: msg}})
}

func (c *Conn) write(m Message) error {
	c.writeMu.Lock()
	defer c.writeMu.Unlock()
	c.mu.Lock()
	closed, err := c.closed, c.closErr
	c.mu.Unlock()
	if closed {
		if err == nil {
			err = ErrClosed
		}
		return err
	}
	return c.enc.Encode(m) // json.Encoder terminates with a newline: the framing
}

func (c *Conn) forget(id int64) {
	c.mu.Lock()
	delete(c.pending, id)
	c.mu.Unlock()
}

func (c *Conn) shutdown(err error) {
	c.mu.Lock()
	if c.closed {
		c.mu.Unlock()
		return
	}
	c.closed = true
	c.closErr = err
	pending := c.pending
	c.pending = map[int64]chan Message{}
	c.mu.Unlock()

	failure := err
	if failure == nil {
		failure = ErrClosed
	}
	for _, ch := range pending {
		ch <- Message{Error: &RPCError{Code: CodeRequestFailed, Message: failure.Error()}}
	}
}

func (c *Conn) Close() error { return c.w.Close() }

var ErrClosed = errors.New("acp: connection closed")

func marshalParams(params any) (json.RawMessage, error) {
	if params == nil {
		return nil, nil
	}
	raw, err := json.Marshal(params)
	if err != nil {
		return nil, fmt.Errorf("acp: encoding params: %w", err)
	}
	return raw, nil
}

// Closed reports whether the read loop has ended: the connection is gone,
// whatever error code a failed call carried.
func (c *Conn) Closed() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.closed
}
