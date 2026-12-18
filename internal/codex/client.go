// Package codex adapts a dedicated official Codex app-server JSONL connection.
// It does not implement OAuth or participate in the free provider catalog.
package codex

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"io"
	"strings"
	"sync"
)

var (
	ErrOptIn       = errors.New("codex: subscription routing requires explicit opt-in")
	ErrAuth        = errors.New("codex: ChatGPT sign-in required")
	ErrProtocol    = errors.New("codex: invalid app-server response")
	ErrUpstream    = errors.New("codex: app-server request failed")
	ErrInteraction = errors.New("codex: interactive request unsupported")
)

// Request is intentionally text-only. Model must be selected by the operator
// from the official runtime's model/list, never inferred from free catalog data.
type Request struct {
	AllowSubscription bool
	Model             string
	Text              string
	// CWD must point to an empty isolated runtime directory, not a user workspace.
	CWD string
}

type message struct {
	ID     json.RawMessage `json:"id"`
	Method string          `json:"method"`
	Params json.RawMessage `json:"params"`
	Result json.RawMessage `json:"result"`
	Error  json.RawMessage `json:"error"`
}

type session struct {
	pending []message
	conn    io.ReadWriteCloser
	scan    *bufio.Scanner
	next    int
	thread  string
	turn    string
	total   int
}

// Run owns conn and closes it on every return and on cancellation. conn must
// represent one dedicated runtime and Close must unblock Read/Write AND stop
// that runtime's work. The caller supervises/reaps the process. Never reuse it.
// emit receives text deltas synchronously; it must respect ctx and must not block
// indefinitely. A nil emit collects only the final output. Errors never contain
// runtime diagnostics, account details, or request content. Partial emitted text
// must not be retried after an error.
func Run(ctx context.Context, conn io.ReadWriteCloser, req Request, emit func(string) error) (string, error) {
	if conn == nil {
		return "", ErrProtocol
	}
	var once sync.Once
	closeConn := func() { once.Do(func() { _ = conn.Close() }) }
	defer closeConn()
	if !req.AllowSubscription {
		return "", ErrOptIn
	}
	if req.Model == "" || req.Text == "" || req.CWD == "" || len(req.Text) > 1<<20 {
		return "", ErrProtocol
	}
	if err := ctx.Err(); err != nil {
		return "", err
	}
	done := make(chan struct{})
	defer close(done)
	go func() {
		select {
		case <-ctx.Done():
			closeConn()
		case <-done:
		}
	}()
	s := &session{conn: conn, scan: bufio.NewScanner(conn)}
	s.scan.Buffer(make([]byte, 4096), 4<<20)
	out, err := s.run(req, emit)
	if ctx.Err() != nil {
		return "", ctx.Err()
	}
	return out, err
}

func (s *session) send(v any) error {
	b, err := json.Marshal(v)
	if err != nil {
		return ErrProtocol
	}
	b = append(b, '\n')
	for len(b) > 0 {
		n, e := s.conn.Write(b)
		if e != nil || n == 0 {
			return ErrUpstream
		}
		b = b[n:]
	}
	return nil
}
func (s *session) read() (message, error) {
	if len(s.pending) > 0 {
		m := s.pending[0]
		s.pending = s.pending[1:]
		return m, nil
	}
	return s.readWire()
}
func (s *session) readWire() (message, error) {
	var m message
	if !s.scan.Scan() {
		return m, ErrProtocol
	}
	b := s.scan.Bytes()
	s.total += len(b)
	if s.total > 32<<20 || json.Unmarshal(b, &m) != nil {
		return m, ErrProtocol
	}
	// No client-side tools, credential refresh, approval, or elicitation handlers.
	if m.Method != "" && len(m.ID) > 0 {
		return m, ErrInteraction
	}
	return m, nil
}
func (s *session) call(method string, params any) (json.RawMessage, error) {
	s.next++
	id := s.next
	if err := s.send(map[string]any{"id": id, "method": method, "params": params}); err != nil {
		return nil, err
	}
	for {
		m, err := s.readWire()
		if err != nil {
			return nil, err
		}
		if m.Method != "" { // Progress may precede the turn/start response.
			if m.Method == "item/agentMessage/delta" || m.Method == "turn/completed" {
				if method != "turn/start" {
					return nil, ErrProtocol
				}
				s.pending = append(s.pending, m)
			}
			continue
		}
		var got int
		if json.Unmarshal(m.ID, &got) != nil || got != id {
			return nil, ErrProtocol
		}
		if len(m.Error) > 0 && string(m.Error) != "null" {
			return nil, ErrUpstream
		}
		if len(m.Result) == 0 || string(m.Result) == "null" {
			return nil, ErrProtocol
		}
		return m.Result, nil
	}
}
func (s *session) run(req Request, emit func(string) error) (string, error) {
	if _, err := s.call("initialize", map[string]any{"clientInfo": map[string]string{"name": "para", "version": "0.1.0"}}); err != nil {
		return "", err
	}
	if err := s.send(map[string]any{"method": "initialized", "params": map[string]any{}}); err != nil {
		return "", err
	}
	raw, err := s.call("account/read", map[string]bool{"refreshToken": false})
	if err != nil {
		return "", err
	}
	var auth struct {
		Account *struct {
			Type string `json:"type"`
		} `json:"account"`
		Requires bool `json:"requiresOpenaiAuth"`
	}
	if json.Unmarshal(raw, &auth) != nil {
		return "", ErrProtocol
	}
	if auth.Account == nil || auth.Account.Type != "chatgpt" || !auth.Requires {
		return "", ErrAuth
	}
	raw, err = s.call("thread/start", map[string]any{"model": req.Model, "modelProvider": "openai", "cwd": req.CWD, "approvalPolicy": "never", "sandbox": "read-only", "ephemeral": true})
	if err != nil {
		return "", err
	}
	var thread struct {
		Thread struct {
			ID string `json:"id"`
		} `json:"thread"`
	}
	if json.Unmarshal(raw, &thread) != nil || thread.Thread.ID == "" {
		return "", ErrProtocol
	}
	s.thread = thread.Thread.ID
	raw, err = s.call("turn/start", map[string]any{"threadId": s.thread, "input": []map[string]any{{"type": "text", "text": req.Text}}, "approvalPolicy": "never", "sandboxPolicy": map[string]any{"type": "readOnly"}})
	if err != nil {
		return "", err
	}
	var turn struct {
		Turn struct {
			ID string `json:"id"`
		} `json:"turn"`
	}
	if json.Unmarshal(raw, &turn) != nil || turn.Turn.ID == "" {
		return "", ErrProtocol
	}
	s.turn = turn.Turn.ID
	var output strings.Builder
	for {
		m, err := s.read()
		if err != nil {
			return "", err
		}
		if len(m.ID) > 0 {
			return "", ErrProtocol
		}
		switch m.Method {
		case "item/agentMessage/delta", "turn/completed":
			var p struct {
				ThreadID string `json:"threadId"`
				TurnID   string `json:"turnId"`
				Delta    string `json:"delta"`
				Turn     struct {
					ID     string `json:"id"`
					Status string `json:"status"`
				} `json:"turn"`
			}
			if json.Unmarshal(m.Params, &p) != nil || p.ThreadID != s.thread {
				return "", ErrProtocol
			}
			if m.Method == "turn/completed" {
				if p.Turn.ID != s.turn {
					return "", ErrProtocol
				}
				if p.Turn.Status != "completed" {
					return "", ErrUpstream
				}
				return output.String(), nil
			}
			if p.TurnID != s.turn {
				return "", ErrProtocol
			}
			output.WriteString(p.Delta)
			if emit != nil {
				if err := emit(p.Delta); err != nil {
					return "", err
				}
			}
		}
	}
}
