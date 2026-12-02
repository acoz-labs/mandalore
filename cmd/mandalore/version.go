package main

import (
	"crypto/sha256"
	"encoding/hex"
	"io"
	"os"
	"runtime"
	"sync"

	"github.com/acoz-labs/mandalore/internal/api"
)

func runtimeMetadata() (map[string]any, error) {
	// Released installers strictly decode this wire contract. Expose new
	// capabilities through operation schemas, not additional version fields.
	return map[string]any{
		"name": "mandalore", "version": version, "source_commit": sourceCommit,
		"protocol_version": api.ProtocolVersion,
		"os":               runtime.GOOS, "arch": runtime.GOARCH, "go_version": runtime.Version(),
		"signet_read_versions": []int{1, 2}, "signet_write_versions": []int{1, 2},
	}, nil
}

// extractBuild names this build to its extraction child, which refuses a
// server built differently (internal/extract). Release builds carry their
// source commit; an unstamped build adds a hash of its own executable, so
// two development builds don't pass for each other either.
func extractBuild() string {
	buildOnce.Do(func() {
		built = version + "+" + sourceCommit
		if sourceCommit != "" {
			return
		}
		if exe, err := os.Executable(); err == nil {
			if f, err := os.Open(exe); err == nil {
				h := sha256.New()
				if _, err := io.Copy(h, f); err == nil {
					built += "dev-" + hex.EncodeToString(h.Sum(nil))[:16]
				}
				_ = f.Close()
			}
		}
	})
	return built
}

var (
	buildOnce sync.Once
	built     string
)
