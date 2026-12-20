package codexlogin

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"
)

type mock struct {
	n      Notification
	early  bool
	stall  bool
	closed bool
	calls  []string
}

func (f *mock) Close() error { f.closed = true; return nil }
func (f *mock) Call(ctx context.Context, method string, p, out any) error {
	f.calls = append(f.calls, method)
	if f.stall && method == "account/login/start" {
		<-ctx.Done()
		return ctx.Err()
	}
	data := `{}`
	switch method {
	case "account/read":
		data = `{"account":null,"secret":"should-never-escape"}`
	case "account/login/start":
		data = `{"type":"chatgptDeviceCode","loginId":"attempt","verificationUrl":"https://auth.openai.com/codex/device","userCode":"ABCD"}`
		if f.early {
			f.n("account/login/completed", json.RawMessage(`{"loginId":"attempt","success":true,"error":"secret"}`))
		}
	}
	return json.Unmarshal([]byte(data), out)
}
func manager(t *testing.T, f *mock) *Manager {
	t.Helper()
	m, e := New(context.Background(), func(n Notification) (Transport, error) { f.n = n; return f, nil }, 10*time.Millisecond)
	if e != nil {
		t.Fatal(e)
	}
	t.Cleanup(func() { m.Close() })
	return m
}
func TestLifecycle(t *testing.T) {
	f := &mock{}
	m := manager(t, f)
	ctx := context.Background()
	c, e := m.Start(ctx, "chatgptDeviceCode")
	if e != nil || c.UserCode != "ABCD" {
		t.Fatal(c, e)
	}
	if _, e = m.Start(ctx, "chatgptDeviceCode"); !errors.Is(e, ErrBusy) {
		t.Fatal(e)
	}
	f.n("account/login/completed", json.RawMessage(`{"loginId":"other","success":true}`))
	if m.Snapshot().State != "pending" {
		t.Fatal(m.Snapshot())
	}
	f.n("account/login/completed", json.RawMessage(`{"loginId":"attempt","success":true}`))
	if !m.Snapshot().Authenticated {
		t.Fatal(m.Snapshot())
	}
	b, _ := json.Marshal(m.Snapshot())
	if strings.Contains(string(b), "secret") {
		t.Fatal(string(b))
	}
	if e = m.Logout(ctx); e != nil || m.Snapshot().State != "signed_out" {
		t.Fatal(e)
	}
	if _, e = m.Start(ctx, "chatgptDeviceCode"); e != nil {
		t.Fatal(e)
	}
	if e = m.Cancel(ctx); e != nil || m.Snapshot().State != "cancelled" {
		t.Fatal(e)
	}
	if e = m.Close(); e != nil {
		t.Fatal(e)
	}
	if _, e = m.Start(ctx, "chatgpt"); !errors.Is(e, ErrClosed) {
		t.Fatal(e)
	}
}
func TestEarlyCompletion(t *testing.T) {
	m := manager(t, &mock{early: true})
	c, e := m.Start(context.Background(), "chatgptDeviceCode")
	if e != nil || c.LoginID != "" || !m.Snapshot().Authenticated {
		t.Fatal(c, e, m.Snapshot())
	}
}
func TestTimeout(t *testing.T) {
	f := &mock{stall: true}
	m := manager(t, f)
	_, e := m.Start(context.Background(), "chatgptDeviceCode")
	if !errors.Is(e, context.DeadlineExceeded) || !f.closed {
		t.Fatal(e)
	}
}
func TestConcurrentStarts(t *testing.T) {
	m := manager(t, &mock{})
	var wg sync.WaitGroup
	for i := 0; i < 10; i++ {
		wg.Add(1)
		go func() { defer wg.Done(); m.Start(context.Background(), "chatgptDeviceCode") }()
	}
	wg.Wait()
	if m.Snapshot().State != "pending" {
		t.Fatal(m.Snapshot())
	}
}
func TestMissingRuntime(t *testing.T) {
	_, e := New(context.Background(), ProcessFactory(ProcessConfig{Executable: "/does/not/exist", StateDir: t.TempDir()}), time.Second)
	if !errors.Is(e, ErrRuntime) {
		t.Fatal(e)
	}
}

func TestCancelledStartAndClose(t *testing.T) {
	f := &mock{stall: true}
	m := manager(t, f)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := m.Start(ctx, "chatgptDeviceCode"); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	if err := m.Close(); err != nil || !f.closed {
		t.Fatal(err)
	}
}

func TestFailureRedactsRuntimeMessage(t *testing.T) {
	m := manager(t, &mock{})
	if _, err := m.Start(context.Background(), "chatgptDeviceCode"); err != nil {
		t.Fatal(err)
	}
	m.notify("account/login/completed", json.RawMessage(`{"loginId":"attempt","success":false,"error":"bearer-secret"}`))
	b, _ := json.Marshal(m.Snapshot())
	if m.Snapshot().State != "failed" || strings.Contains(string(b), "bearer-secret") {
		t.Fatal(string(b))
	}
}
