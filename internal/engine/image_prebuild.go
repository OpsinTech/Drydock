package engine

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"log"
	"os"
	"sort"
	"strings"
	"testing"
	"time"

	"agentflow/internal/domain"
	"agentflow/internal/runtime"
)

const (
	imagePrebuildEnabledEnv  = "AGENTFLOW_IMAGE_PREBUILD"
	prebuildBrowserImageEnv  = "AGENTFLOW_PREBUILD_BROWSER_IMAGE"
	imagePrebuildIntervalEnv = "AGENTFLOW_IMAGE_PREBUILD_INTERVAL"
)

const (
	defaultImagePrebuildInterval = 15 * time.Minute
	imagePrebuildInitialDelay    = 15 * time.Second
	imagePrebuildTimeout         = 15 * time.Minute
	imagePrebuildFailureBackoff  = time.Hour
)

func (e *Engine) imagePrebuildSkipped(key string, now time.Time) bool {
	e.imagePrebuildSkipMu.Lock()
	defer e.imagePrebuildSkipMu.Unlock()
	until, ok := e.imagePrebuildSkip[key]
	return ok && now.Before(until)
}

func (e *Engine) markImagePrebuildFailure(key string, now time.Time) {
	e.imagePrebuildSkipMu.Lock()
	defer e.imagePrebuildSkipMu.Unlock()
	if e.imagePrebuildSkip == nil {
		e.imagePrebuildSkip = map[string]time.Time{}
	}
	e.imagePrebuildSkip[key] = now.Add(imagePrebuildFailureBackoff)
}

func (e *Engine) clearImagePrebuildFailure(key string) {
	e.imagePrebuildSkipMu.Lock()
	defer e.imagePrebuildSkipMu.Unlock()
	delete(e.imagePrebuildSkip, key)
}

func imagePrebuildDockerfileKey(df domain.DockerfileDefinition) string {
	h := sha256.New()
	fmt.Fprintf(h, "%s\x00%s\x00", df.ID, df.Content)
	keys := make([]string, 0, len(df.Files))
	for k := range df.Files {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		fmt.Fprintf(h, "%s\x00%d\x00%s", k, len(df.Files[k]), df.Files[k])
	}
	return hex.EncodeToString(h.Sum(nil))
}

func imagePrebuildEnabled() bool {
	raw := strings.ToLower(strings.TrimSpace(os.Getenv(imagePrebuildEnabledEnv)))
	switch raw {
	case "0", "off", "false", "disabled":
		return false
	default:
		return true
	}
}

func prebuildBrowserImageEnabled() bool {
	raw := strings.ToLower(strings.TrimSpace(os.Getenv(prebuildBrowserImageEnv)))
	switch raw {
	case "0", "off", "false", "disabled":
		return false
	default:
		return true
	}
}

func imagePrebuildInterval() time.Duration {
	raw := strings.ToLower(strings.TrimSpace(os.Getenv(imagePrebuildIntervalEnv)))
	switch raw {
	case "":
		return defaultImagePrebuildInterval
	case "0", "off", "false", "disabled":
		return 0
	}
	interval, err := time.ParseDuration(raw)
	if err != nil || interval <= 0 {
		log.Printf("%s=%q: invalid image prebuild interval, using %s", imagePrebuildIntervalEnv, raw, defaultImagePrebuildInterval)
		return defaultImagePrebuildInterval
	}
	return interval
}

func (e *Engine) startImagePrebuild(ctx context.Context) {
	if testing.Testing() || !imagePrebuildEnabled() {
		return
	}
	select {
	case <-ctx.Done():
		return
	case <-time.After(imagePrebuildInitialDelay):
	}
	e.prebuildImagesOnce(ctx)
	interval := imagePrebuildInterval()
	if interval <= 0 {
		return
	}
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			e.prebuildImagesOnce(ctx)
		}
	}
}

func (e *Engine) prebuildImagesOnce(ctx context.Context) {
	if !e.imagePrebuildMu.TryLock() {
		return
	}
	defer e.imagePrebuildMu.Unlock()
	if e.repo == nil || e.sandboxes == nil || !runtime.DockerAvailable() || !runtime.DockerReady() {
		return
	}
	if dockerfiles, err := e.repo.SandboxDockerfiles(); err != nil {
		log.Printf("image prebuild: list sandbox dockerfiles: %v", err)
	} else {
		for _, df := range dockerfiles {
			if ctx.Err() != nil {
				return
			}
			key := imagePrebuildDockerfileKey(df)
			if e.imagePrebuildSkipped(key, time.Now()) {
				continue
			}
			if strings.TrimSpace(df.Content) == "" || e.sandboxes.DockerImageCached(ctx, df) {
				continue
			}
			buildCtx, cancel := context.WithTimeout(ctx, imagePrebuildTimeout)
			err := e.sandboxes.PrebuildDockerImage(buildCtx, df)
			cancel()
			if err == nil {
				e.clearImagePrebuildFailure(key)
			} else if ctx.Err() == nil {
				e.markImagePrebuildFailure(key, time.Now())
				log.Printf("image prebuild: dockerfile %s: %v", df.ID, err)
			}
		}
	}
	const browserKey = "browser"
	if ctx.Err() == nil && prebuildBrowserImageEnabled() && runtime.BrowserEnabled() && !runtime.BrowserImageCached(ctx) && !e.imagePrebuildSkipped(browserKey, time.Now()) {
		browserCtx, cancel := context.WithTimeout(ctx, imagePrebuildTimeout)
		_, err := runtime.EnsureBrowserImage(browserCtx)
		cancel()
		if err == nil {
			e.clearImagePrebuildFailure(browserKey)
		} else if ctx.Err() == nil {
			e.markImagePrebuildFailure(browserKey, time.Now())
			log.Printf("image prebuild: browser image: %v", err)
		}
	}
}
