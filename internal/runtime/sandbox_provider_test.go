package runtime

import (
	"context"
	"errors"
	"slices"
	"strings"
	"sync"
	"testing"

	"agentflow/internal/domain"
)

type stubProviderSandbox struct {
	id        string
	workspace string
	closed    bool
}

func (s *stubProviderSandbox) ID() string        { return s.id }
func (s *stubProviderSandbox) Workspace() string { return s.workspace }
func (s *stubProviderSandbox) Exec(context.Context, CommandSpec, EventSink) (string, error) {
	return "", nil
}
func (s *stubProviderSandbox) Close(context.Context) error {
	s.closed = true
	return nil
}

func TestDefaultSandboxProviderRegistry(t *testing.T) {
	names := DefaultSandboxProviderRegistry().Names()
	for _, want := range []string{"bwrap", "docker", "local", "seatbelt"} {
		if !slices.Contains(names, want) {
			t.Fatalf("default registry missing %q: got %v", want, names)
		}
	}
}

func TestSandboxProviderRegistryCustomAndClone(t *testing.T) {
	reg := NewSandboxProviderRegistry()
	if err := reg.Register(nil); err == nil {
		t.Fatal("expected nil provider to be rejected")
	}
	if err := reg.Register(NewSandboxProvider("", func(context.Context, SandboxCreateRequest) (Sandbox, error) {
		return nil, nil
	})); err == nil {
		t.Fatal("expected empty provider name to be rejected")
	}

	var captured SandboxCreateRequest
	err := reg.Register(NewSandboxProvider("  Custom-Cloud ", func(_ context.Context, req SandboxCreateRequest) (Sandbox, error) {
		captured = req
		return &stubProviderSandbox{id: req.ID, workspace: req.Workspace}, nil
	}))
	if err != nil {
		t.Fatalf("register custom provider: %v", err)
	}
	if names := reg.Names(); len(names) != 1 || names[0] != "custom-cloud" {
		t.Fatalf("Names() = %v, want [custom-cloud]", names)
	}
	if _, ok := reg.Get("CUSTOM-CLOUD"); !ok {
		t.Fatal("Get should normalize driver name")
	}

	clone := reg.Clone()
	reg.Unregister("custom-cloud")
	if _, ok := reg.Get("custom-cloud"); ok {
		t.Fatal("original registry should no longer contain unregistered provider")
	}
	sb, err := clone.Create(context.Background(), SandboxCreateRequest{
		Kind:      "sandbox",
		ID:        "id-1",
		Workspace: "/tmp/ws",
		Profile:   domain.SandboxProfile{Driver: " Custom-Cloud ", Environment: map[string]string{"A": "B"}},
	})
	if err != nil {
		t.Fatalf("clone Create: %v", err)
	}
	if captured.ID != "id-1" || captured.Workspace != "/tmp/ws" || sb.ID() != "id-1" {
		t.Fatalf("unexpected request/sandbox: captured=%+v sb=%+v", captured, sb)
	}

	if _, err := clone.Create(context.Background(), SandboxCreateRequest{
		Kind:    "runner sandbox",
		Profile: domain.SandboxProfile{Driver: "missing-driver"},
	}); err == nil || err.Error() != `unsupported runner sandbox driver "missing-driver"` {
		t.Fatalf("unknown driver error = %v", err)
	}

	// Empty driver defaults to local on default registry.
	localSB, err := DefaultSandboxProviderRegistry().Create(context.Background(), SandboxCreateRequest{
		Kind:      "sandbox",
		ID:        "empty-driver",
		Workspace: t.TempDir(),
		Profile:   domain.SandboxProfile{},
	})
	if err != nil {
		t.Fatalf("empty driver create: %v", err)
	}
	if _, ok := localSB.(*localSandbox); !ok {
		t.Fatalf("expected *localSandbox for empty driver, got %T", localSB)
	}
}

func TestManagerSetProviderRegistryIsolated(t *testing.T) {
	reg := NewSandboxProviderRegistry()
	if err := reg.Register(NewSandboxProvider("external-k8s", func(_ context.Context, req SandboxCreateRequest) (Sandbox, error) {
		return &stubProviderSandbox{id: req.ID, workspace: req.Workspace}, nil
	})); err != nil {
		t.Fatal(err)
	}
	root := t.TempDir()
	m := NewManager(root)
	m.SetProviderRegistry(reg)

	sb, err := m.AcquireRun(context.Background(), "run-k8s", domain.SandboxProfile{Driver: "external-k8s"}, SandboxRequirements{}, RunCredentials{}, SandboxResources{})
	if err != nil {
		t.Fatalf("AcquireRun with custom provider manager: %v", err)
	}
	if sb.ID() != "run-k8s" || !strings.HasPrefix(sb.Workspace(), root) {
		t.Fatalf("unexpected sandbox: id=%q workspace=%q", sb.ID(), sb.Workspace())
	}
	if err := sb.Close(context.Background()); err != nil {
		t.Fatalf("close sandbox: %v", err)
	}

	// Default global registry must not have been mutated.
	if slices.Contains(RegisteredSandboxProviders(), "external-k8s") {
		t.Fatal("Manager.SetProviderRegistry must not mutate the global registry")
	}

	// Global RegisterSandboxProvider / UnregisterSandboxProvider syncs domain validation.
	const globalDriver = "test-ext-provider"
	if domain.ConversationSandboxDriver(globalDriver) {
		t.Fatal("unregistered driver must not be allowed by ConversationSandboxDriver")
	}
	if err := RegisterSandboxProvider(NewSandboxProvider(globalDriver, func(_ context.Context, req SandboxCreateRequest) (Sandbox, error) {
		return &stubProviderSandbox{id: req.ID, workspace: req.Workspace}, nil
	})); err != nil {
		t.Fatalf("RegisterSandboxProvider: %v", err)
	}
	defer UnregisterSandboxProvider(globalDriver)
	if !domain.ConversationSandboxDriver(globalDriver) {
		t.Fatal("registered driver should be allowed by ConversationSandboxDriver")
	}
	if err := domain.ValidateSandboxAssets(domain.SandboxProfile{ID: "p1", Driver: globalDriver}); err != nil {
		t.Fatalf("ValidateSandboxAssets should allow registered driver: %v", err)
	}
	UnregisterSandboxProvider(globalDriver)
	if domain.ConversationSandboxDriver(globalDriver) {
		t.Fatal("unregistered driver should be disallowed again")
	}
}

func TestManagerProviderRegistryConcurrencyAndNil(t *testing.T) {
	var nilMgr *Manager
	nilMgr.SetProviderRegistry(nil)
	if nilMgr.providerRegistry() != defaultSandboxProviders {
		t.Fatal("nil manager should fall back to default registry")
	}

	m := NewManager(t.TempDir())
	reg := NewSandboxProviderRegistry()
	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		for i := 0; i < 200; i++ {
			m.SetProviderRegistry(reg)
			m.SetProviderRegistry(nil)
		}
	}()
	go func() {
		defer wg.Done()
		for i := 0; i < 200; i++ {
			if got := m.providerRegistry(); got == nil {
				t.Error("providerRegistry returned nil")
				return
			}
		}
	}()
	wg.Wait()
}

func TestDockerSandboxClosed(t *testing.T) {
	sb := &dockerSandbox{id: "closed-test", name: "closed-test", closed: true}
	ctx := context.Background()
	if err := sb.WarmStart(ctx); !errors.Is(err, ErrSandboxClosed) {
		t.Fatalf("WarmStart closed err = %v, want ErrSandboxClosed", err)
	}
	if err := sb.ensureStarted(ctx); !errors.Is(err, ErrSandboxClosed) {
		t.Fatalf("ensureStarted closed err = %v, want ErrSandboxClosed", err)
	}
	if err := sb.start(ctx, dockerStartRecreate); !errors.Is(err, ErrSandboxClosed) {
		t.Fatalf("start(recreate) closed err = %v, want ErrSandboxClosed", err)
	}
	if !sb.isClosed() {
		t.Fatal("isClosed = false, want true")
	}
	if _, err := sb.ensureBrowser(ctx, "closed-test", nil); !errors.Is(err, ErrSandboxClosed) {
		t.Fatalf("ensureBrowser closed err = %v, want ErrSandboxClosed", err)
	}
}

func TestDockerSandboxStartCloseRaceReturnsClosed(t *testing.T) {
	sb := &dockerSandbox{id: "race-test", name: "", builtImage: "alpine:latest"}
	sb.startMu.Lock()
	errCh := make(chan error, 1)
	go func() {
		errCh <- sb.ensureStarted(context.Background())
	}()
	if err := sb.Close(context.Background()); err != nil {
		t.Fatalf("Close err = %v", err)
	}
	sb.startMu.Unlock()
	if err := <-errCh; !errors.Is(err, ErrSandboxClosed) {
		t.Fatalf("ensureStarted after Close err = %v, want ErrSandboxClosed", err)
	}
	if !sb.isClosed() {
		t.Fatal("isClosed = false, want true")
	}
}
