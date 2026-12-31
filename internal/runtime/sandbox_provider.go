package runtime

import (
	"context"
	"fmt"
	"sort"
	"strings"
	"sync"

	"agentflow/internal/domain"
)

// SandboxCreateRequest carries everything needed to construct a sandbox for a
// resolved driver. Kind only names the caller in unsupported-driver errors.
type SandboxCreateRequest struct {
	Kind         string
	ID           string
	Workspace    string
	Profile      domain.SandboxProfile
	Requirements SandboxRequirements
	Dockerfile   domain.DockerfileDefinition
	Manager      *Manager
}

// SandboxProvider builds a Sandbox implementation for one or more driver names.
type SandboxProvider interface {
	Name() string
	Create(ctx context.Context, req SandboxCreateRequest) (Sandbox, error)
}

// SandboxProviderFunc adapts a function to SandboxProvider.
type SandboxProviderFunc func(ctx context.Context, req SandboxCreateRequest) (Sandbox, error)

type funcSandboxProvider struct {
	name string
	fn   SandboxProviderFunc
}

func (p *funcSandboxProvider) Name() string { return p.name }

func (p *funcSandboxProvider) Create(ctx context.Context, req SandboxCreateRequest) (Sandbox, error) {
	return p.fn(ctx, req)
}

// NewSandboxProvider constructs a SandboxProvider backed by fn.
func NewSandboxProvider(name string, fn SandboxProviderFunc) SandboxProvider {
	return &funcSandboxProvider{name: name, fn: fn}
}

// SandboxProviderRegistry maps normalized driver names to SandboxProvider
// implementations. It is safe for concurrent use.
type SandboxProviderRegistry struct {
	mu        sync.RWMutex
	providers map[string]SandboxProvider
}

func NewSandboxProviderRegistry() *SandboxProviderRegistry {
	return &SandboxProviderRegistry{providers: map[string]SandboxProvider{}}
}

func normalizeSandboxProviderName(name string) string {
	return strings.ToLower(strings.TrimSpace(name))
}

// Clone returns an independent copy of the registry.
func (r *SandboxProviderRegistry) Clone() *SandboxProviderRegistry {
	clone := NewSandboxProviderRegistry()
	if r == nil {
		return clone
	}
	r.mu.RLock()
	defer r.mu.RUnlock()
	for key, provider := range r.providers {
		clone.providers[key] = provider
	}
	return clone
}

// Register adds or replaces a provider under provider.Name().
func (r *SandboxProviderRegistry) Register(provider SandboxProvider) error {
	if r == nil {
		return fmt.Errorf("sandbox provider registry is nil")
	}
	if provider == nil {
		return fmt.Errorf("sandbox provider must not be nil")
	}
	key := normalizeSandboxProviderName(provider.Name())
	if key == "" {
		return fmt.Errorf("sandbox provider name must not be empty")
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.providers[key] = provider
	return nil
}

// Unregister removes the provider registered under name.
func (r *SandboxProviderRegistry) Unregister(name string) {
	if r == nil {
		return
	}
	key := normalizeSandboxProviderName(name)
	if key == "" {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	delete(r.providers, key)
}

// Get returns the provider registered under name.
func (r *SandboxProviderRegistry) Get(name string) (SandboxProvider, bool) {
	if r == nil {
		return nil, false
	}
	key := normalizeSandboxProviderName(name)
	if key == "" {
		return nil, false
	}
	r.mu.RLock()
	defer r.mu.RUnlock()
	provider, ok := r.providers[key]
	return provider, ok
}

// Names returns sorted registered provider names.
func (r *SandboxProviderRegistry) Names() []string {
	if r == nil {
		return nil
	}
	r.mu.RLock()
	defer r.mu.RUnlock()
	names := make([]string, 0, len(r.providers))
	for name := range r.providers {
		names = append(names, name)
	}
	sort.Strings(names)
	return names
}

// Create resolves req.Profile.Driver through the registry and builds a sandbox.
// An empty driver defaults to "local".
func (r *SandboxProviderRegistry) Create(ctx context.Context, req SandboxCreateRequest) (Sandbox, error) {
	driver := normalizeSandboxProviderName(req.Profile.Driver)
	if driver == "" {
		driver = "local"
	}
	provider, ok := r.Get(driver)
	if !ok {
		return nil, fmt.Errorf("unsupported %s driver %q", req.Kind, req.Profile.Driver)
	}
	return provider.Create(ctx, req)
}

var defaultSandboxProviders = newDefaultSandboxProviderRegistry()

func newDefaultSandboxProviderRegistry() *SandboxProviderRegistry {
	reg := NewSandboxProviderRegistry()
	_ = reg.Register(NewSandboxProvider("local", func(_ context.Context, req SandboxCreateRequest) (Sandbox, error) {
		return &localSandbox{id: req.ID, workspace: req.Workspace, environment: req.Profile.Environment}, nil
	}))
	_ = reg.Register(NewSandboxProvider("seatbelt", func(_ context.Context, req SandboxCreateRequest) (Sandbox, error) {
		return createSeatbelt(req.ID, req.Workspace, req.Profile, req.Requirements)
	}))
	_ = reg.Register(NewSandboxProvider("bwrap", func(_ context.Context, req SandboxCreateRequest) (Sandbox, error) {
		return createBwrap(req.ID, req.Workspace, req.Profile, req.Requirements)
	}))
	_ = reg.Register(NewSandboxProvider("docker", func(ctx context.Context, req SandboxCreateRequest) (Sandbox, error) {
		sandbox, err := createDocker(ctx, req.ID, req.Workspace, req.Profile, req.Requirements, req.Dockerfile)
		if err != nil {
			return nil, err
		}
		if docker, ok := sandbox.(*dockerSandbox); ok && req.Manager != nil {
			docker.imageCache = req.Manager.imageCache
		}
		return sandbox, nil
	}))
	return reg
}

// DefaultSandboxProviderRegistry returns the process-wide default registry.
func DefaultSandboxProviderRegistry() *SandboxProviderRegistry {
	return defaultSandboxProviders
}

// RegisterSandboxProvider registers a sandbox provider in the default registry
// and marks its driver name as allowed in domain catalog validation.
func RegisterSandboxProvider(provider SandboxProvider) error {
	if err := defaultSandboxProviders.Register(provider); err != nil {
		return err
	}
	domain.RegisterExternalSandboxDriver(provider.Name())
	return nil
}

// UnregisterSandboxProvider removes a sandbox provider from the default registry.
func UnregisterSandboxProvider(name string) {
	defaultSandboxProviders.Unregister(name)
	domain.UnregisterExternalSandboxDriver(name)
}

// RegisteredSandboxProviders lists sorted provider names in the default registry.
func RegisteredSandboxProviders() []string {
	return defaultSandboxProviders.Names()
}
