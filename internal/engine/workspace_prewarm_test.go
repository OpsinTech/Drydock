package engine

import (
	"context"
	"testing"

	"agentflow/internal/repo"
	"agentflow/internal/runtime"
)

func TestRunEnvironmentBeginPrewarmGeneration(t *testing.T) {
	env := &runEnvironment{}
	ctx1, done1 := env.beginPrewarm(context.Background())
	if ctx1 == nil || done1 == nil {
		t.Fatal("expected first prewarm context")
	}
	ctx2, done2 := env.beginPrewarm(context.Background())
	if ctx2 == nil || done2 == nil {
		t.Fatal("expected second prewarm context")
	}
	defer done2()
	if ctx1.Err() == nil {
		t.Fatal("expected first prewarm context to be cancelled when second starts")
	}
	if ctx2.Err() != nil {
		t.Fatalf("second prewarm context should remain active, got %v", ctx2.Err())
	}

	// Finishing the superseded first prewarm must not clear the second cancel handle.
	done1()
	env.cancelPrewarm()
	if ctx2.Err() == nil {
		t.Fatal("cancelPrewarm did not cancel second prewarm context")
	}
}

func TestWorkspacePrewarmEnvHelpers(t *testing.T) {
	t.Run("prewarmContainerEnabled default true", func(t *testing.T) {
		t.Setenv(prewarmContainerEnv, "")
		if !prewarmContainerEnabled() {
			t.Fatal("expected container prewarm enabled by default")
		}
		for _, v := range []string{"0", "off", "false", "disabled", " FALSE "} {
			t.Setenv(prewarmContainerEnv, v)
			if prewarmContainerEnabled() {
				t.Fatalf("%q should disable container prewarm", v)
			}
		}
		for _, v := range []string{"1", "on", "true"} {
			t.Setenv(prewarmContainerEnv, v)
			if !prewarmContainerEnabled() {
				t.Fatalf("%q should enable container prewarm", v)
			}
		}
	})

	t.Run("prewarmBrowserEnabled default false", func(t *testing.T) {
		t.Setenv(prewarmBrowserEnv, "")
		if prewarmBrowserEnabled() {
			t.Fatal("expected browser prewarm disabled by default")
		}
		for _, v := range []string{"0", "off", "false", "disabled", "no"} {
			t.Setenv(prewarmBrowserEnv, v)
			if prewarmBrowserEnabled() {
				t.Fatalf("%q should keep browser prewarm disabled", v)
			}
		}
		for _, v := range []string{"1", "on", "true", "YES"} {
			t.Setenv(prewarmBrowserEnv, v)
			if !prewarmBrowserEnabled() {
				t.Fatalf("%q should enable browser prewarm", v)
			}
		}
	})
}

func TestDetachRunEnvironmentCancelsPrewarm(t *testing.T) {
	store, err := repo.OpenTest()
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	e := New(store, runtime.NewManager(t.TempDir()))
	env := &runEnvironment{}
	prewarmCtx, done := env.beginPrewarm(context.Background())
	finished := make(chan struct{})
	go func() {
		defer done()
		<-prewarmCtx.Done()
		close(finished)
	}()
	e.runEnvMu.Lock()
	e.runEnvs["r-detach"] = env
	e.runEnvMu.Unlock()
	e.detachRunEnvironment("r-detach")
	if prewarmCtx.Err() == nil {
		t.Fatal("detachRunEnvironment did not cancel active prewarm")
	}
	select {
	case <-finished:
	default:
		t.Fatal("detachRunEnvironment returned before prewarm goroutine exited")
	}
	e.runEnvMu.Lock()
	remaining := e.runEnvs["r-detach"]
	e.runEnvMu.Unlock()
	if remaining != nil {
		t.Fatalf("expected run env removed after detach, got %p", remaining)
	}
}
