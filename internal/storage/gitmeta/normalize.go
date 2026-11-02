package gitmeta

import (
	"context"
	"path/filepath"
	"sync"

	"agentrepo/internal/sessions"
)

var evalSymlinks = filepath.EvalSymlinks

var localResolve = struct {
	sync.Mutex
	inFlight map[string]struct{}
	sem      chan struct{}
}{inFlight: map[string]struct{}{}, sem: make(chan struct{}, 4)}

func localKey(ctx context.Context, deviceID, directory string) string {
	p := resolveLocalPath(ctx, directory)
	return sessions.LocalRepoKey(deviceID, p)
}
func resolveLocalPath(ctx context.Context, directory string) string {
	p := filepath.Clean(directory)
	select {
	case <-ctx.Done():
		return p
	default:
	}
	localResolve.Lock()
	if _, ok := localResolve.inFlight[p]; ok {
		localResolve.Unlock()
		return p
	}
	select {
	case localResolve.sem <- struct{}{}:
		localResolve.inFlight[p] = struct{}{}
		localResolve.Unlock()
	default:
		localResolve.Unlock()
		return p
	}
	// Keep p immutable: the asynchronous cleanup must release the original key.
	resolved := make(chan string, 1)
	go func() {
		defer func() {
			localResolve.Lock()
			delete(localResolve.inFlight, p)
			<-localResolve.sem
			localResolve.Unlock()
		}()
		if value, err := evalSymlinks(p); err == nil {
			resolved <- value
		} else {
			resolved <- p
		}
	}()
	select {
	case value := <-resolved:
		return value
	case <-ctx.Done():
		return p
	}
}
