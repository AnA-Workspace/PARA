// Package codexlogin manages an isolated official Codex app-server login.
// It never exports runtime credentials or reads authentication files.
package codexlogin

import (
	"context"
	"encoding/json"
	"errors"
	"sync"
	"time"
)

var (
	ErrClosed   = errors.New("Codex login runtime is closed")
	ErrRuntime  = errors.New("Codex runtime unavailable; configure an absolute official codex executable and a dedicated PARA state directory")
	ErrProtocol = errors.New("Codex authentication protocol failed")
	ErrBusy     = errors.New("a Codex login is already pending")
)

// Transport must deliver notifications in wire order, including before Call returns.
// Close must unblock Call and stop all transport goroutines.
type Transport interface {
	Call(context.Context, string, any, any) error
	Close() error
}
type Notification func(method string, params json.RawMessage)
type Factory func(Notification) (Transport, error)

type Status struct {
	State         string `json:"state"` // signed_out, pending, connected, failed, cancelled, closed
	Authenticated bool   `json:"authenticated"`
}

// Challenge contains only the official runtime's user-facing login ceremony.
// Do not log it or put it in a URL; clear it when the attempt completes.
type Challenge struct {
	Type            string `json:"type"`
	LoginID         string `json:"loginId"`
	AuthURL         string `json:"authUrl,omitempty"`
	VerificationURL string `json:"verificationUrl,omitempty"`
	UserCode        string `json:"userCode,omitempty"`
}
type Manager struct {
	op        sync.Mutex
	mu        sync.Mutex
	transport Transport
	status    Status
	loginID   string
	early     map[string]bool
	timeout   time.Duration
	closed    bool
}

// New initializes the protocol. It does not begin login. Factory is injectable
// for tests; production callers use ProcessFactory. Each RPC has a finite limit.
func New(ctx context.Context, factory Factory, timeout time.Duration) (*Manager, error) {
	if timeout <= 0 {
		timeout = 15 * time.Second
	}
	m := &Manager{status: Status{State: "signed_out"}, timeout: timeout, early: make(map[string]bool)}
	t, err := factory(m.notify)
	if err != nil {
		return nil, ErrRuntime
	}
	m.transport = t
	if err = m.call(ctx, "initialize", map[string]any{"clientInfo": map[string]string{"name": "para", "version": "1"}}, &struct{}{}); err != nil {
		t.Close()
		return nil, err
	}
	// The transport sends initialized after the initialize response.
	if err = m.refresh(ctx); err != nil {
		t.Close()
		return nil, err
	}
	return m, nil
}
func (m *Manager) call(ctx context.Context, method string, params, out any) error {
	ctx, cancel := context.WithTimeout(ctx, m.timeout)
	defer cancel()
	if err := m.transport.Call(ctx, method, params, out); err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return ErrProtocol
	}
	return nil
}
func (m *Manager) refresh(ctx context.Context) error {
	var r struct {
		Account *struct {
			Type string `json:"type"`
		} `json:"account"`
	}
	if err := m.call(ctx, "account/read", map[string]bool{"refreshToken": false}, &r); err != nil {
		return err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	m.status.Authenticated = r.Account != nil && r.Account.Type == "chatgpt"
	if m.status.State != "pending" {
		if m.status.Authenticated {
			m.status.State = "connected"
		} else {
			m.status.State = "signed_out"
		}
	}
	return nil
}
func (m *Manager) Snapshot() Status { m.mu.Lock(); defer m.mu.Unlock(); return m.status }
func (m *Manager) Status(ctx context.Context) (Status, error) {
	m.op.Lock()
	defer m.op.Unlock()
	if m.closed {
		return m.Snapshot(), ErrClosed
	}
	err := m.refresh(ctx)
	return m.Snapshot(), err
}
func (m *Manager) Start(ctx context.Context, flow string) (Challenge, error) {
	m.op.Lock()
	defer m.op.Unlock()
	if m.closed {
		return Challenge{}, ErrClosed
	}
	if flow != "chatgpt" && flow != "chatgptDeviceCode" {
		return Challenge{}, ErrProtocol
	}
	m.mu.Lock()
	if m.status.State == "pending" {
		m.mu.Unlock()
		return Challenge{}, ErrBusy
	}
	m.early = make(map[string]bool)
	m.mu.Unlock()
	var c Challenge
	if err := m.call(ctx, "account/login/start", map[string]string{"type": flow}, &c); err != nil {
		// An indeterminate start may have opened a callback; terminate it.
		m.closeLocked()
		return Challenge{}, err
	}
	if c.Type != flow || c.LoginID == "" {
		m.closeLocked()
		return Challenge{}, ErrProtocol
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	m.loginID = c.LoginID
	m.status.State = "pending"
	if ok, exists := m.early[c.LoginID]; exists {
		m.complete(ok)
		c = Challenge{}
	}
	return c, nil
}
func (m *Manager) complete(ok bool) {
	m.loginID = ""
	if ok {
		m.status = Status{State: "connected", Authenticated: true}
	} else {
		m.status.State = "failed"
	}
}
func (m *Manager) notify(method string, p json.RawMessage) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.status.State == "closed" {
		return
	}
	switch method {
	case "account/login/completed":
		var n struct {
			LoginID string `json:"loginId"`
			Success bool   `json:"success"`
		}
		if json.Unmarshal(p, &n) != nil || n.LoginID == "" {
			return
		}
		if n.LoginID == m.loginID {
			m.complete(n.Success)
		} else if len(m.early) < 8 {
			m.early[n.LoginID] = n.Success
		}
	case "account/updated":
		var n struct {
			AuthMode string `json:"authMode"`
		}
		if json.Unmarshal(p, &n) == nil {
			m.status.Authenticated = n.AuthMode == "chatgpt"
		}
	}
}
func (m *Manager) Cancel(ctx context.Context) error {
	m.op.Lock()
	defer m.op.Unlock()
	if m.closed {
		return ErrClosed
	}
	m.mu.Lock()
	id := m.loginID
	m.mu.Unlock()
	if id == "" {
		return nil
	}
	if err := m.call(ctx, "account/login/cancel", map[string]string{"loginId": id}, &struct{}{}); err != nil {
		m.closeLocked()
		return err
	}
	m.mu.Lock()
	m.loginID = ""
	m.status.State = "cancelled"
	m.early = make(map[string]bool)
	m.mu.Unlock()
	return nil
}
func (m *Manager) Logout(ctx context.Context) error {
	m.op.Lock()
	defer m.op.Unlock()
	if m.closed {
		return ErrClosed
	}
	if err := m.call(ctx, "account/logout", nil, &struct{}{}); err != nil {
		return err
	}
	m.mu.Lock()
	m.loginID = ""
	m.status = Status{State: "signed_out"}
	m.early = make(map[string]bool)
	m.mu.Unlock()
	return nil
}
func (m *Manager) closeLocked() error {
	m.closed = true
	m.mu.Lock()
	m.status = Status{State: "closed"}
	m.loginID = ""
	m.mu.Unlock()
	return m.transport.Close()
}
func (m *Manager) Close() error {
	m.op.Lock()
	defer m.op.Unlock()
	if m.closed {
		return nil
	}
	return m.closeLocked()
}
