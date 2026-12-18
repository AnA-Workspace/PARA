package codex

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net"
	"strings"
	"testing"
	"time"
)

type mockConn struct {
	*strings.Reader
	written bytes.Buffer
	closed  bool
}

func (m *mockConn) Write(b []byte) (int, error) { return m.written.Write(b) }
func (m *mockConn) Close() error                { m.closed = true; return nil }
func mock(lines string) *mockConn               { return &mockConn{Reader: strings.NewReader(lines)} }
func request() Request {
	return Request{AllowSubscription: true, Model: "operator-selected-model", Text: "hello", CWD: "/isolated"}
}

const auth = `{"id":1,"result":{}}
{"id":2,"result":{"account":{"type":"chatgpt","email":"secret@example.com"},"requiresOpenaiAuth":true}}
`
const thread = `{"id":3,"result":{"thread":{"id":"thr"}}}
{"id":4,"result":{"turn":{"id":"turn"}}}
`
const delta = `{"method":"item/agentMessage/delta","params":{"threadId":"thr","turnId":"turn","delta":"hello"}}
`
const completed = `{"method":"turn/completed","params":{"threadId":"thr","turn":{"id":"turn","status":"completed"}}}
`

func TestRun(t *testing.T) {
	for _, stream := range []bool{false, true} {
		t.Run(map[bool]string{true: "stream", false: "collected"}[stream], func(t *testing.T) {
			c := mock(auth + thread + delta + completed)
			var got strings.Builder
			var emit func(string) error
			if stream {
				emit = func(v string) error { got.WriteString(v); return nil }
			}
			out, err := Run(context.Background(), c, request(), emit)
			if err != nil || out != "hello" || !c.closed {
				t.Fatalf("out %q err %v closed %v", out, err, c.closed)
			}
			if stream && got.String() != out {
				t.Fatal("missing emitted delta")
			}
			lines := strings.Split(strings.TrimSpace(c.written.String()), "\n")
			methods := []string{"initialize", "initialized", "account/read", "thread/start", "turn/start"}
			for i, line := range lines {
				var m struct {
					Method string
					Params map[string]any
				}
				if json.Unmarshal([]byte(line), &m) != nil || m.Method != methods[i] {
					t.Fatal(line)
				}
				if m.Method == "thread/start" && (m.Params["modelProvider"] != "openai" || m.Params["ephemeral"] != true || m.Params["sandbox"] != "read-only" || m.Params["approvalPolicy"] != "never") {
					t.Fatal(line)
				}
			}
			if len(lines) != len(methods) {
				t.Fatalf("sent %d messages", len(lines))
			}
		})
	}
}
func TestEarlyNotifications(t *testing.T) {
	c := mock(auth + strings.Replace(thread, `{"id":4`, delta+`{"id":4`, 1) + completed)
	out, err := Run(context.Background(), c, request(), nil)
	if err != nil || out != "hello" {
		t.Fatalf("%q %v", out, err)
	}
}
func TestFailures(t *testing.T) {
	cases := []struct {
		name, input string
		want        error
	}{
		{"signed out", `{"id":1,"result":{}}
{"id":2,"result":{"account":null,"requiresOpenaiAuth":true}}
`, ErrAuth},
		{"api key", strings.Replace(auth, "chatgpt", "apiKey", 1), ErrAuth},
		{"rpc error", `{"id":1,"error":{"code":-1,"message":"SECRET"}}
`, ErrUpstream},
		{"wrong id", `{"id":9,"result":{}}
`, ErrProtocol},
		{"malformed", "not json\n", ErrProtocol},
		{"EOF", auth, ErrProtocol},
		{"oversized", strings.Repeat("x", (4<<20)+1) + "\n", ErrProtocol},
		{"failed turn", auth + thread + strings.Replace(completed, "completed\"}", "failed\"}", 1), ErrUpstream},
		{"wrong thread", auth + thread + strings.Replace(delta, "thr\"", "other\"", 1), ErrProtocol},
		{"wrong turn", auth + thread + strings.Replace(completed, "\"turn\",", "\"other\",", 1), ErrProtocol},
		{"approval", auth + thread + `{"id":"srv","method":"item/commandExecution/requestApproval","params":{}}
`, ErrInteraction},
	}
	for _, tt := range cases {
		t.Run(tt.name, func(t *testing.T) {
			c := mock(tt.input)
			_, err := Run(context.Background(), c, request(), nil)
			if !errors.Is(err, tt.want) || !c.closed {
				t.Fatalf("got %v want %v", err, tt.want)
			}
		})
	}
}
func TestOptIn(t *testing.T) {
	c := mock("")
	r := request()
	r.AllowSubscription = false
	_, err := Run(context.Background(), c, r, nil)
	if err != ErrOptIn || c.written.Len() != 0 || !c.closed {
		t.Fatal(err)
	}
}
func TestEmitError(t *testing.T) {
	c := mock(auth + thread + delta + completed)
	want := errors.New("downstream closed")
	_, err := Run(context.Background(), c, request(), func(string) error { return want })
	if err != want || !c.closed {
		t.Fatal(err)
	}
}
func TestCancellation(t *testing.T) {
	c, server := net.Pipe()
	defer server.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	_, err := Run(ctx, c, request(), nil)
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatal(err)
	}
}
