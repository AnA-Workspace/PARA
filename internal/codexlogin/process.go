package codexlogin

import (
	"bufio"
	"context"
	"encoding/json"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"sync"
)

// ProcessConfig requires an administrator-selected absolute executable and an
// absolute private PARA state root. Never point StateDir at a user's Codex home.
type ProcessConfig struct{ Executable, StateDir string }

func ProcessFactory(cfg ProcessConfig) Factory {
	return func(notify Notification) (Transport, error) {
		if !filepath.IsAbs(cfg.Executable) || !filepath.IsAbs(cfg.StateDir) {
			return nil, ErrRuntime
		}
		// Reject symlinks in every existing ancestor of the state root.
		for p := filepath.Clean(cfg.StateDir); ; p = filepath.Dir(p) {
			if s, e := os.Lstat(p); e == nil && s.Mode()&os.ModeSymlink != 0 {
				return nil, ErrRuntime
			}
			if p == filepath.Dir(p) {
				break
			}
		}
		home := filepath.Join(cfg.StateDir, "para-codex-login")
		if s, e := os.Lstat(home); e == nil && (!s.IsDir() || s.Mode()&os.ModeSymlink != 0) {
			return nil, ErrRuntime
		}
		if err := os.MkdirAll(home, 0700); err != nil {
			return nil, ErrRuntime
		}
		if err := os.Chmod(home, 0700); err != nil {
			return nil, ErrRuntime
		}
		cmd := exec.Command(cfg.Executable, "-c", `cli_auth_credentials_store="file"`, "app-server", "--listen", "stdio://")
		cmd.Dir = home
		// Do not inherit provider keys, proxy settings, CODEX_HOME, or user config.
		cmd.Env = []string{"HOME=" + home, "CODEX_HOME=" + home, "PATH=/usr/bin:/bin"}
		cmd.Stderr = io.Discard
		in, err := cmd.StdinPipe()
		if err != nil {
			return nil, ErrRuntime
		}
		out, err := cmd.StdoutPipe()
		if err != nil {
			in.Close()
			return nil, ErrRuntime
		}
		if err = cmd.Start(); err != nil {
			in.Close()
			out.Close()
			return nil, ErrRuntime
		}
		p := &process{cmd: cmd, in: in, out: out, reply: make(chan wire, 1), done: make(chan struct{}), exited: make(chan struct{})}
		go func() { cmd.Wait(); close(p.exited) }()
		go p.read(notify)
		return p, nil
	}
}

type wire struct {
	ID     *uint64         `json:"id"`
	Method string          `json:"method"`
	Params json.RawMessage `json:"params"`
	Result json.RawMessage `json:"result"`
	Error  json.RawMessage `json:"error"`
}
type process struct {
	cmd    *exec.Cmd
	in     io.WriteCloser
	out    io.ReadCloser
	mu     sync.Mutex
	once   sync.Once
	next   uint64
	reply  chan wire
	done   chan struct{}
	exited chan struct{}
}

func (p *process) read(notify Notification) {
	defer p.Close()
	scanner := bufio.NewScanner(p.out)
	scanner.Buffer(make([]byte, 4096), 1024*1024)
	for scanner.Scan() {
		var w wire
		if json.Unmarshal(scanner.Bytes(), &w) != nil {
			return
		}
		if w.ID != nil {
			if w.Method != "" {
				return
			}
			select {
			case p.reply <- w:
			case <-p.done:
				return
			}
		} else if w.Method != "" {
			notify(w.Method, w.Params)
		}
	}
}
func (p *process) Call(ctx context.Context, method string, params, out any) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	select {
	case <-p.done:
		return ErrClosed
	default:
	}
	p.next++
	id := p.next
	payload, err := json.Marshal(map[string]any{"id": id, "method": method, "params": params})
	if err != nil {
		return ErrProtocol
	}
	// Pipe writes are bounded by context as well as reads.
	written := make(chan error, 1)
	go func() { _, e := p.in.Write(append(payload, '\n')); written <- e }()
	select {
	case err = <-written:
		if err != nil {
			return ErrProtocol
		}
	case <-ctx.Done():
		p.Close()
		return ctx.Err()
	case <-p.done:
		return ErrClosed
	}
	select {
	case w := <-p.reply:
		if w.ID == nil || *w.ID != id || len(w.Error) > 0 && string(w.Error) != "null" {
			return ErrProtocol
		}
		if method == "initialize" {
			if _, err = p.in.Write([]byte("{\"method\":\"initialized\",\"params\":{}}\n")); err != nil {
				return ErrProtocol
			}
		}
		if out != nil && json.Unmarshal(w.Result, out) != nil {
			return ErrProtocol
		}
		return nil
	case <-ctx.Done():
		p.Close()
		return ctx.Err()
	case <-p.done:
		return ErrClosed
	}
}
func (p *process) Close() error {
	p.once.Do(func() { close(p.done); p.in.Close(); p.out.Close(); p.cmd.Process.Kill() })
	<-p.exited
	return nil
}
