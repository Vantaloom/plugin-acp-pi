package main

import (
	"context"
	"fmt"
	"os"
	"sync"
	"time"

	"vantaloom.dev/plugins/acp-pi/bridge"
)

// The adapter process lives as long as the kernel: it asks a pi binary for its version once (per path, size and
// modification time) and hands the answer to every bridge it launches, instead of each session spawning
// `pi --version` before pi itself — a second cold start that a busy machine can push past its timeout.

type versionKey struct {
	path string
	size int64
	mod  time.Time
}

var (
	versionMu    sync.Mutex
	versionCache = map[versionKey]string{}
)

// piVersionOf is how a launch learns pi's version (a variable so tests need no real binary).
var piVersionOf = cachedPiVersion

func cachedPiVersion(ctx context.Context, path string, prefix []string) (string, error) {
	st, err := os.Stat(path)
	if err != nil {
		return "", fmt.Errorf("pi executable %s: %w", path, err)
	}
	key := versionKey{path: path, size: st.Size(), mod: st.ModTime()}
	versionMu.Lock()
	v, ok := versionCache[key]
	versionMu.Unlock()
	if ok && len(prefix) == 0 {
		return v, nil
	}
	v, err = bridge.ProbeVersion(ctx, path, prefix)
	if err != nil {
		return "", err
	}
	if len(prefix) == 0 {
		versionMu.Lock()
		versionCache[key] = v
		versionMu.Unlock()
	}
	return v, nil
}
