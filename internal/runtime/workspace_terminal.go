package runtime

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"os"
	"os/exec"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"agentflow/internal/domain"
	"github.com/creack/pty"
	"golang.org/x/sys/unix"
)

// TerminalPool owns transient PTYs on the machine that owns the workspace.
// HTTP ops require the run to be paused for human editing; no exclusive editor lease.
// A disconnected browser loses its shell after 15 seconds without polling.
type TerminalPool struct {
	mu       sync.Mutex
	sessions map[string]*workspaceTerminal
}
type workspaceTerminal struct {
	mu             sync.Mutex
	scope          string
	file           *os.File
	cmd            *exec.Cmd
	home           string
	output         []byte
	exited         bool
	processExited  atomic.Bool
	timer          *time.Timer
	done           chan struct{}
	release        func()
	once           sync.Once
	notify         chan struct{}
	streamActive   bool
	streamID       uint64
	streamReplaced chan struct{}
	expiresAt      time.Time
	closeFn        func()
}
type TerminalResult struct {
	ID     string `json:"id"`
	Data   []byte `json:"data,omitempty"`
	Exited bool   `json:"exited"`
}

// Handle is the legacy local-only terminal entry point. Production callers
// should use HandleSandbox so terminals share the run's actual isolation driver.
func (p *TerminalPool) Handle(root, scope string, req domain.WorkspaceTerminalRequest, release func()) (TerminalResult, error) {
	return p.handle(scope, req, release, func() (*exec.Cmd, string, error) {
		if info, err := os.Stat(root); err != nil || !info.IsDir() {
			return nil, "", fmt.Errorf("工作区不可用")
		}
		home, err := os.MkdirTemp("", "agentflow-terminal-home-")
		if err != nil {
			return nil, "", err
		}
		cmd := exec.Command("/bin/sh", "-c", terminalShellLaunch)
		cmd.Dir = root
		cmd.Env = terminalBaseEnvironment(home)
		return cmd, home, nil
	})
}

// HandleSandbox opens a PTY through the same driver and environment overlay as
// the LOOP sandbox. ctx covers opening/driver preparation only; after a successful
// open the pool's expiry/close owns the shell lifetime, not an HTTP request.
// A successful open transfers release to the pool (called exactly once on close).
// On a failed open release is NOT called; the caller still owns that cleanup.
// Non-open operations do not need a sandbox and ignore release.
func (p *TerminalPool) HandleSandbox(ctx context.Context, sandbox Sandbox, scope string, req domain.WorkspaceTerminalRequest, release func()) (TerminalResult, error) {
	return p.HandleSandboxWithGit(ctx, sandbox, scope, req, release, TerminalGitCredentials{})
}

// TerminalGitCredentials contains only the credentials of the terminal's caller.
type TerminalGitCredentials struct {
	HTTPS   map[string]domain.GitHTTPExecutionCredential
	SSHKeys map[string]string
}

// HandleSandboxWithGit binds the caller's Git credentials for the terminal's lifetime.
func (p *TerminalPool) HandleSandboxWithGit(ctx context.Context, sandbox Sandbox, scope string, req domain.WorkspaceTerminalRequest, release func(), credentials TerminalGitCredentials) (TerminalResult, error) {
	if req.Operation != "open" {
		return p.handle(scope, req, nil, nil)
	}
	if _, err := terminalTTL(req); err != nil {
		return TerminalResult{}, err
	}
	releaseTerminal := func() {}
	if s, ok := unwrapSandbox(sandbox).(*dockerSandbox); ok {
		releaseTerminal = s.reserveTerminal()
	}
	stopSSH := func() {}
	var bind func(*CommandSpec) error
	if len(credentials.SSHKeys) > 0 && sandbox != nil {
		bind = func(command *CommandSpec) error {
			stop, err := BindTerminalGitSSH(ctx, sandbox, command, credentials.SSHKeys)
			if err == nil {
				stopSSH = stop
			}
			return err
		}
	}
	cmd, home, err := sandboxTerminalCommandWithBinding(ctx, sandbox, credentials.HTTPS, bind)
	if err != nil {
		stopSSH()
		releaseTerminal()
		return TerminalResult{}, err
	}
	ownedRelease := func() {
		stopSSH()
		sandboxTerminalCleanup(sandbox, home)
		releaseTerminal()
		if release != nil {
			release()
		}
	}
	result, err := p.handle(scope, req, ownedRelease, func() (*exec.Cmd, string, error) { return cmd, home, nil })
	if err != nil {
		stopSSH()
		sandboxTerminalCleanup(sandbox, home)
		_ = removeTerminalHome(home)
		releaseTerminal()
	}
	return result, err
}

func (p *TerminalPool) handle(scope string, req domain.WorkspaceTerminalRequest, release func(), openCommand func() (*exec.Cmd, string, error)) (TerminalResult, error) {
	ttl, err := terminalTTL(req)
	if err != nil {
		return TerminalResult{}, err
	}
	p.mu.Lock()
	if p.sessions == nil {
		p.sessions = map[string]*workspaceTerminal{}
	}
	if req.Operation == "open" {
		defer p.mu.Unlock()
		count := 0
		for _, s := range p.sessions {
			if s.scope == scope {
				count++
			}
		}
		if count >= 2 || len(p.sessions) >= 64 {
			return TerminalResult{}, fmt.Errorf("终端数量已达上限，请先关闭已有终端")
		}
		cmd, home, err := openCommand()
		if err != nil {
			return TerminalResult{}, err
		}
		random := make([]byte, 24)
		if _, err = rand.Read(random); err != nil {
			_ = removeTerminalHome(home)
			return TerminalResult{}, err
		}
		file, err := pty.StartWithSize(cmd, terminalSize(req))
		if err != nil {
			_ = removeTerminalHome(home)
			return TerminalResult{}, err
		}
		id := hex.EncodeToString(random)
		s := &workspaceTerminal{scope: scope, file: file, cmd: cmd, home: home, done: make(chan struct{}), release: release, notify: make(chan struct{}, 1), expiresAt: req.ExpiresAt}
		p.sessions[id] = s
		s.closeFn = func() { p.close(id) }
		s.timer = time.AfterFunc(ttl, s.closeFn)
		go func() {
			defer close(s.done)
			buf := make([]byte, 8192)
			for {
				n, err := file.Read(buf)
				if n > 0 {
					s.mu.Lock()
					if len(s.output)+n > 256*1024 {
						s.output = []byte("\r\n[输出过多，较早内容已省略]\r\n")
					}
					s.output = append(s.output, buf[:n]...)
					s.signalStream()
					s.mu.Unlock()
				}
				if err != nil {
					break
				}
			}
		}()
		go func() {
			cmd.Wait()
			s.processExited.Store(true)
			s.mu.Lock()
			s.exited = true
			s.signalStream()
			s.mu.Unlock()
			s.stop()
		}()
		return TerminalResult{ID: id}, nil
	}
	s := p.sessions[req.ID]
	if s == nil || s.scope != scope {
		p.mu.Unlock()
		return TerminalResult{}, fmt.Errorf("终端已关闭或无权访问")
	}
	if s.streamActive {
		s.resetExpiryTimer()
	} else {
		s.timer.Reset(ttl)
	}
	switch req.Operation {
	case "read":
		s.mu.Lock()
		result := TerminalResult{ID: req.ID, Data: append([]byte(nil), s.output...), Exited: s.exited}
		s.output = nil
		s.mu.Unlock()
		stopSession := false
		if result.Exited {
			select {
			case <-s.done:
				delete(p.sessions, req.ID)
				if s.timer != nil {
					s.timer.Stop()
				}
				stopSession = true
			default:
				result.Exited = false
			}
		}
		p.mu.Unlock()
		if stopSession {
			s.stop()
		}
		return result, nil
	case "input":
		if len(req.Data) > 32768 {
			p.mu.Unlock()
			return TerminalResult{}, fmt.Errorf("终端输入过长")
		}
		file := s.file
		id := req.ID
		p.mu.Unlock()
		written := make(chan error, 1)
		go func() { _, err := file.Write([]byte(req.Data)); written <- err }()
		select {
		case err := <-written:
			if err != nil {
				return TerminalResult{}, err
			}
		case <-time.After(2 * time.Second):
			p.close(id)
			return TerminalResult{}, fmt.Errorf("终端输入超时，连接已关闭")
		}
	case "resize":
		file := s.file
		p.mu.Unlock()
		if err := pty.Setsize(file, terminalSize(req)); err != nil {
			return TerminalResult{}, err
		}
	case "close":
		delete(p.sessions, req.ID)
		if s.timer != nil {
			s.timer.Stop()
		}
		p.mu.Unlock()
		s.stop()
	default:
		p.mu.Unlock()
		return TerminalResult{}, fmt.Errorf("未知终端操作")
	}
	return TerminalResult{ID: req.ID}, nil
}

// AttachStream registers a WebSocket stream on a terminal opened with the
// same scope. While a stream is attached, the 15s HTTP-poll expiry timer is
// stopped; an ExpiresAt from the editor lease still ends the shell. detach is
// idempotent: it drops the last holder to a short grace window instead of
// killing the PTY, so a websocket drop or reconnect keeps the shell (and its
// scrollback) alive; an explicit "close" op still destroys it immediately.
func (p *TerminalPool) AttachStream(scope, id string) (notify <-chan struct{}, done <-chan struct{}, replaced <-chan struct{}, detach func(), ok bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	s := p.sessions[id]
	if s == nil || s.scope != scope {
		return nil, nil, nil, nil, false
	}
	s.mu.Lock()
	if s.streamActive && s.streamReplaced != nil {
		close(s.streamReplaced)
	}
	s.streamReplaced = make(chan struct{})
	replacedCh := s.streamReplaced
	s.streamID++
	s.streamActive = true
	myID := s.streamID
	s.timer.Stop()
	if !s.expiresAt.IsZero() {
		s.resetExpiryTimerLocked()
	}
	s.mu.Unlock()
	var once sync.Once
	return s.notify, s.done, replacedCh, func() {
		once.Do(func() {
			stopOutsideLock := false
			p.mu.Lock()
			if p.sessions[id] != s {
				p.mu.Unlock()
				return
			}
			s.mu.Lock()
			if s.streamID != myID {
				s.mu.Unlock()
				p.mu.Unlock()
				return
			}
			s.streamActive = false
			doneClosed := false
			select {
			case <-s.done:
				doneClosed = true
			default:
			}
			if s.exited || doneClosed {
				if len(s.output) == 0 && doneClosed {
					delete(p.sessions, id)
					s.timer.Stop()
					s.mu.Unlock()
					p.mu.Unlock()
					s.stop()
					return
				}
				s.mu.Unlock()
				// Process exited but buffered output or reader goroutine still needs bounded grace.
				grace := terminalStreamGrace
				if !s.expiresAt.IsZero() {
					left := time.Until(s.expiresAt) - time.Second
					if left <= 0 {
						delete(p.sessions, id)
						s.timer.Stop()
						p.mu.Unlock()
						s.stop()
						return
					}
					if left < grace {
						grace = left
					}
				}
				s.timer.Stop()
				s.timer.Reset(grace)
				p.mu.Unlock()
				return
			}
			s.mu.Unlock()
			// No stream is left but the shell is still running: hold it for a
			// grace window so a reconnect resumes the same PTY.
			grace := terminalStreamGrace
			if !s.expiresAt.IsZero() {
				left := time.Until(s.expiresAt) - time.Second
				if left <= 0 {
					delete(p.sessions, id)
					s.timer.Stop()
					stopOutsideLock = true
				} else {
					if left < grace {
						grace = left
					}
					s.timer.Stop()
					s.timer.Reset(grace)
				}
			} else {
				s.timer.Stop()
				s.timer.Reset(grace)
			}
			p.mu.Unlock()
			if stopOutsideLock {
				s.stop()
			}
		})
	}, true
}

// resetExpiryTimer re-arms the expiry timer for an attached stream. The 15s
// HTTP-poll deadline does not apply while a stream holds the terminal, but an
// editor lease that carries ExpiresAt still ends the shell on time.
func (s *workspaceTerminal) resetExpiryTimer() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.resetExpiryTimerLocked()
}

func (s *workspaceTerminal) resetExpiryTimerLocked() {
	if s.closeFn == nil {
		return
	}
	if s.expiresAt.IsZero() {
		s.timer.Stop()
		return
	}
	left := time.Until(s.expiresAt) - time.Second
	if left <= 0 {
		s.timer.Stop()
		go s.closeFn()
		return
	}
	s.timer.Stop()
	s.timer.Reset(left)
}

// signalStream must be called with s.mu held. It coalesces output bursts into
// one notification; readers drain all buffered output before the next read.
func (s *workspaceTerminal) signalStream() {
	if s.notify == nil {
		return
	}
	select {
	case s.notify <- struct{}{}:
	default:
	}
}

// terminalStreamGrace is how long a PTY outlives its last websocket stream so a
// reconnect (or an HTTP-poll fallback) can pick the same shell back up.
const terminalStreamGrace = 15 * time.Second

func terminalTTL(req domain.WorkspaceTerminalRequest) (time.Duration, error) {
	ttl := terminalStreamGrace
	if !req.ExpiresAt.IsZero() {
		left := time.Until(req.ExpiresAt) - time.Second
		if left <= 0 {
			return 0, fmt.Errorf("工作区编辑会话已过期，请重新打开终端")
		}
		if left < ttl {
			ttl = left
		}
	}
	return ttl, nil
}

func terminalSize(req domain.WorkspaceTerminalRequest) *pty.Winsize {
	cols, rows := req.Cols, req.Rows
	if cols < 20 || cols > 500 {
		cols = 100
	}
	if rows < 5 || rows > 200 {
		rows = 30
	}
	return &pty.Winsize{Cols: uint16(cols), Rows: uint16(rows)}
}
func (s *workspaceTerminal) stop() {
	s.once.Do(func() {
		fg := -1
		if s.file != nil {
			// Use SyscallConn instead of Fd(): Fd() switches the PTY into
			// blocking mode, which can prevent Close from waking the reader
			// goroutine's netpoll Read.
			if conn, err := s.file.SyscallConn(); err == nil {
				_ = conn.Control(func(fd uintptr) {
					if v, err := unix.IoctlGetInt(int(fd), unix.TIOCGPGRP); err == nil {
						fg = v
					}
				})
			}
			// Closing the controlling PTY also hangs up the foreground process group.
		}
		pid := 0
		if s.cmd != nil && s.cmd.Process != nil {
			pid = s.cmd.Process.Pid
		}
		// Never signal a PID that cmd.Wait() has already reaped: after reap the
		// PID can be reused by an unrelated process group.
		if !s.processExited.Load() && pid > 1 {
			_ = syscall.Kill(-pid, syscall.SIGHUP)
		}
		if s.file != nil {
			s.file.Close()
		}
		if !s.processExited.Load() && pid > 1 {
			time.Sleep(100 * time.Millisecond)
			if !s.processExited.Load() {
				if fg > 1 {
					_ = syscall.Kill(-fg, syscall.SIGKILL)
				}
				_ = syscall.Kill(-pid, syscall.SIGKILL)
			}
		}
		if s.release != nil {
			s.release()
		}
		_ = removeTerminalHome(s.home)
	})
}
func (p *TerminalPool) close(id string) {
	p.mu.Lock()
	s := p.sessions[id]
	if s != nil {
		delete(p.sessions, id)
		if s.timer != nil {
			s.timer.Stop()
		}
	}
	p.mu.Unlock()
	if s != nil {
		s.stop()
	}
}
func (p *TerminalPool) CloseScope(scope string) {
	p.mu.Lock()
	var stopping []*workspaceTerminal
	for id, s := range p.sessions {
		if s.scope == scope {
			delete(p.sessions, id)
			if s.timer != nil {
				s.timer.Stop()
			}
			stopping = append(stopping, s)
		}
	}
	p.mu.Unlock()
	for _, s := range stopping {
		s.stop()
	}
}

func (p *TerminalPool) Active() bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	return len(p.sessions) != 0
}

func (p *TerminalPool) HasScope(scope string) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	for _, s := range p.sessions {
		if s.scope == scope {
			return true
		}
	}
	return false
}

// HasRunScope guards snapshot/reclamation even for group terminals that do not
// hold the ordinary exclusive execution gate.
func (p *TerminalPool) HasRunScope(runID string) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	for _, s := range p.sessions {
		if strings.HasPrefix(s.scope, runID+":") {
			return true
		}
	}
	return false
}
