package runtime

import (
	"sync"
	"testing"
	"time"

	"agentflow/internal/domain"
)

func TestTerminalAttachStreamSuspendsPollExpiry(t *testing.T) {
	var pool TerminalPool
	opened, err := pool.Handle(t.TempDir(), "stream:1", domain.WorkspaceTerminalRequest{Operation: "open"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer pool.CloseScope("stream:1")
	notify, done, _, detach, ok := pool.AttachStream("stream:1", opened.ID)
	if !ok || notify == nil || done == nil {
		t.Fatal("attach failed")
	}
	time.Sleep(1200 * time.Millisecond)
	if _, err := pool.Handle(t.TempDir(), "stream:1", domain.WorkspaceTerminalRequest{Operation: "read", ID: opened.ID}, nil); err != nil {
		t.Fatalf("attached shell expired: %v", err)
	}
	detach()
}

// A dropped websocket must not kill the shell: the last holder detaching leaves
// a grace window in which the same PTY can be read (or re-attached) again.
// Only an explicit "close" destroys it.
func TestTerminalDetachHoldsGraceWindow(t *testing.T) {
	var pool TerminalPool
	opened, err := pool.Handle(t.TempDir(), "stream:grace", domain.WorkspaceTerminalRequest{Operation: "open"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer pool.CloseScope("stream:grace")
	if _, _, _, detach, ok := pool.AttachStream("stream:grace", opened.ID); !ok {
		t.Fatal("attach failed")
	} else {
		detach()
	}
	// Inside the grace window the PTY is still alive and can take input.
	if _, err := pool.Handle(t.TempDir(), "stream:grace", domain.WorkspaceTerminalRequest{
		Operation: "input", ID: opened.ID, Data: "echo grace\n",
	}, nil); err != nil {
		t.Fatalf("shell did not survive detach: %v", err)
	}
	if !pool.HasScope("stream:grace") {
		t.Fatal("session disappeared on detach")
	}
	// Reconnecting picks the same shell back up.
	if _, _, _, detach, ok := pool.AttachStream("stream:grace", opened.ID); !ok {
		t.Fatal("re-attach failed")
	} else {
		detach()
	}
	// An explicit close destroys it immediately.
	if _, err := pool.Handle(t.TempDir(), "stream:grace", domain.WorkspaceTerminalRequest{
		Operation: "close", ID: opened.ID,
	}, nil); err != nil {
		t.Fatalf("explicit close failed: %v", err)
	}
	if pool.HasScope("stream:grace") {
		t.Fatal("session survived an explicit close")
	}
	if _, err := pool.Handle(t.TempDir(), "stream:grace", domain.WorkspaceTerminalRequest{
		Operation: "read", ID: opened.ID,
	}, nil); err == nil {
		t.Fatal("closed shell was still readable")
	}
}

func TestTerminalStreamReplacementDoesNotDropSecondStream(t *testing.T) {
	var pool TerminalPool
	opened, err := pool.Handle(t.TempDir(), "stream:replace", domain.WorkspaceTerminalRequest{Operation: "open"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer pool.CloseScope("stream:replace")

	_, _, replaced1, detach1, ok := pool.AttachStream("stream:replace", opened.ID)
	if !ok {
		t.Fatal("first attach failed")
	}
	_, _, replaced2, detach2, ok := pool.AttachStream("stream:replace", opened.ID)
	if !ok {
		t.Fatal("second attach failed")
	}
	select {
	case <-replaced1:
	default:
		t.Fatal("second attach did not signal first stream replacement")
	}
	select {
	case <-replaced2:
		t.Fatal("second stream replacement channel should remain open")
	default:
	}
	// Calling the stale first stream's detach must not drop or expire the second stream.
	detach1()
	if !pool.HasScope("stream:replace") {
		t.Fatal("stale detach dropped the session")
	}
	pool.mu.Lock()
	s := pool.sessions[opened.ID]
	pool.mu.Unlock()
	if s == nil {
		t.Fatal("session missing")
	}
	s.mu.Lock()
	active := s.streamActive
	s.mu.Unlock()
	if !active {
		t.Fatal("stale detach marked second stream inactive")
	}
	detach2()
}

func TestTerminalDetachReapsExitedSessionByState(t *testing.T) {
	var pool TerminalPool
	opened, err := pool.Handle(t.TempDir(), "stream:exit", domain.WorkspaceTerminalRequest{Operation: "open"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer pool.CloseScope("stream:exit")
	_, done, _, detach, ok := pool.AttachStream("stream:exit", opened.ID)
	if !ok {
		t.Fatal("attach failed")
	}
	if _, err := pool.Handle(t.TempDir(), "stream:exit", domain.WorkspaceTerminalRequest{
		Operation: "input", ID: opened.ID, Data: "exit\n",
	}, nil); err != nil {
		t.Fatalf("input exit: %v", err)
	}
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("shell did not exit")
	}
	// Exited with buffered output: detach must keep the session during bounded grace.
	detach()
	if !pool.HasScope("stream:exit") {
		t.Fatal("exited session with buffered output was reaped immediately on detach")
	}
	// Re-attach, clear buffered output, and detach: exited + drained + done closed -> immediate reap.
	_, _, _, detach2, ok := pool.AttachStream("stream:exit", opened.ID)
	if !ok {
		t.Fatal("re-attach failed")
	}
	pool.mu.Lock()
	s := pool.sessions[opened.ID]
	pool.mu.Unlock()
	s.mu.Lock()
	s.output = nil
	s.mu.Unlock()
	detach2()
	if pool.HasScope("stream:exit") {
		t.Fatal("exited drained session was not reaped on detach")
	}
}

func TestTerminalPoolConcurrentLifecycleRace(t *testing.T) {
	var pool TerminalPool
	dir := t.TempDir()
	scopes := []string{"race:1", "race:2"}
	defer func() {
		for _, scope := range scopes {
			pool.CloseScope(scope)
		}
	}()

	var wg sync.WaitGroup
	for _, scope := range scopes {
		scope := scope
		wg.Add(4)
		go func() {
			defer wg.Done()
			for i := 0; i < 3; i++ {
				opened, err := pool.Handle(dir, scope, domain.WorkspaceTerminalRequest{Operation: "open"}, nil)
				if err != nil {
					return
				}
				_, _ = pool.Handle(dir, scope, domain.WorkspaceTerminalRequest{Operation: "read", ID: opened.ID}, nil)
				_, _ = pool.Handle(dir, scope, domain.WorkspaceTerminalRequest{Operation: "input", ID: opened.ID, Data: "echo hi\n"}, nil)
				_, _ = pool.Handle(dir, scope, domain.WorkspaceTerminalRequest{Operation: "close", ID: opened.ID}, nil)
			}
		}()
		go func() {
			defer wg.Done()
			for i := 0; i < 6; i++ {
				opened, err := pool.Handle(dir, scope, domain.WorkspaceTerminalRequest{Operation: "open"}, nil)
				if err != nil {
					continue
				}
				if _, _, _, detach, ok := pool.AttachStream(scope, opened.ID); ok {
					_, _ = pool.Handle(dir, scope, domain.WorkspaceTerminalRequest{Operation: "read", ID: opened.ID}, nil)
					detach()
				}
				time.Sleep(5 * time.Millisecond)
			}
		}()
		go func() {
			defer wg.Done()
			for i := 0; i < 4; i++ {
				opened, err := pool.Handle(dir, scope, domain.WorkspaceTerminalRequest{Operation: "open"}, nil)
				if err != nil {
					return
				}
				if _, _, _, detach, ok := pool.AttachStream(scope, opened.ID); ok {
					detach()
				}
				_, _ = pool.Handle(dir, scope, domain.WorkspaceTerminalRequest{Operation: "read", ID: opened.ID}, nil)
			}
		}()
		go func() {
			defer wg.Done()
			for i := 0; i < 3; i++ {
				time.Sleep(10 * time.Millisecond)
				pool.CloseScope(scope)
			}
		}()
	}
	wg.Wait()
}
