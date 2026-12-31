package engine

import (
	"testing"
	"time"

	"agentflow/internal/domain"
)

func TestImagePrebuildEnvHelpers(t *testing.T) {
	t.Run("imagePrebuildEnabled default true", func(t *testing.T) {
		t.Setenv(imagePrebuildEnabledEnv, "")
		if !imagePrebuildEnabled() {
			t.Fatal("expected enabled by default")
		}
		for _, v := range []string{"0", "off", "FALSE", "disabled", " off "} {
			t.Setenv(imagePrebuildEnabledEnv, v)
			if imagePrebuildEnabled() {
				t.Fatalf("%q should disable image prebuild", v)
			}
		}
		for _, v := range []string{"1", "on", "true"} {
			t.Setenv(imagePrebuildEnabledEnv, v)
			if !imagePrebuildEnabled() {
				t.Fatalf("%q should enable image prebuild", v)
			}
		}
	})

	t.Run("prebuildBrowserImageEnabled default true", func(t *testing.T) {
		t.Setenv(prebuildBrowserImageEnv, "")
		if !prebuildBrowserImageEnabled() {
			t.Fatal("expected browser prebuild enabled by default")
		}
		for _, v := range []string{"0", "off", "false", "disabled"} {
			t.Setenv(prebuildBrowserImageEnv, v)
			if prebuildBrowserImageEnabled() {
				t.Fatalf("%q should disable browser image prebuild", v)
			}
		}
	})

	t.Run("imagePrebuildInterval", func(t *testing.T) {
		t.Setenv(imagePrebuildIntervalEnv, "")
		if got := imagePrebuildInterval(); got != defaultImagePrebuildInterval {
			t.Fatalf("default interval = %v, want %v", got, defaultImagePrebuildInterval)
		}
		for _, v := range []string{"0", "off", "false", "disabled"} {
			t.Setenv(imagePrebuildIntervalEnv, v)
			if got := imagePrebuildInterval(); got != 0 {
				t.Fatalf("%q interval = %v, want 0", v, got)
			}
		}
		t.Setenv(imagePrebuildIntervalEnv, "45m")
		if got := imagePrebuildInterval(); got != 45*time.Minute {
			t.Fatalf("45m interval = %v", got)
		}
		t.Setenv(imagePrebuildIntervalEnv, "not-a-duration")
		if got := imagePrebuildInterval(); got != defaultImagePrebuildInterval {
			t.Fatalf("invalid interval = %v, want default %v", got, defaultImagePrebuildInterval)
		}
		t.Setenv(imagePrebuildIntervalEnv, "-5m")
		if got := imagePrebuildInterval(); got != defaultImagePrebuildInterval {
			t.Fatalf("negative interval = %v, want default %v", got, defaultImagePrebuildInterval)
		}
	})
}

func TestImagePrebuildFailureBackoff(t *testing.T) {
	e := New(nil, nil)
	now := time.Now()
	if e.imagePrebuildSkipped("k1", now) {
		t.Fatal("fresh key should not be skipped")
	}
	e.markImagePrebuildFailure("k1", now)
	if !e.imagePrebuildSkipped("k1", now.Add(30*time.Minute)) {
		t.Fatal("failed key should be skipped during backoff")
	}
	if e.imagePrebuildSkipped("k1", now.Add(imagePrebuildFailureBackoff+time.Second)) {
		t.Fatal("failed key should be retried after backoff")
	}
	e.clearImagePrebuildFailure("k1")
	if e.imagePrebuildSkipped("k1", now.Add(time.Second)) {
		t.Fatal("cleared key should not be skipped")
	}

	base := domain.DockerfileDefinition{ID: "df-1", Content: "FROM alpine"}
	k1 := imagePrebuildDockerfileKey(base)
	contentChanged := base
	contentChanged.Content = "FROM ubuntu"
	if imagePrebuildDockerfileKey(contentChanged) == k1 {
		t.Fatal("key should change when Dockerfile content changes")
	}
	filesA := base
	filesA.Files = map[string]string{"a.sh": "echo 1"}
	filesB := base
	filesB.Files = map[string]string{"a.sh": "echo 2"}
	if imagePrebuildDockerfileKey(filesA) == imagePrebuildDockerfileKey(filesB) {
		t.Fatal("key should change when Dockerfile files change")
	}
}
