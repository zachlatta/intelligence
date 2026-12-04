package gateway

import (
	"context"
	"errors"
	"sync"
)

// errCut cuts a stream whose gateway token a hard revoke ended (Proxy.Cut, SecretRoutes.Cut).
var errCut = errors.New("gateway token revoked: stream cut")

// inFlight is the requests in flight by gateway token id, so a hard revoke can cut them all at
// once. The zero value is ready.
type inFlight struct {
	mu sync.Mutex
	m  map[string]map[*flight]struct{}
}

type flight struct{ cancel context.CancelCauseFunc }

// track registers a request in flight for the token id until the returned func is called.
func (f *inFlight) track(id string, cancel context.CancelCauseFunc) func() {
	fl := &flight{cancel: cancel}
	f.mu.Lock()
	if f.m == nil {
		f.m = map[string]map[*flight]struct{}{}
	}
	if f.m[id] == nil {
		f.m[id] = map[*flight]struct{}{}
	}
	f.m[id][fl] = struct{}{}
	f.mu.Unlock()
	return func() {
		f.mu.Lock()
		delete(f.m[id], fl)
		if len(f.m[id]) == 0 {
			delete(f.m, id)
		}
		f.mu.Unlock()
	}
}

// cut cancels every request in flight on the token id with errCut, and returns how many.
func (f *inFlight) cut(id string) int {
	f.mu.Lock()
	fs := f.m[id]
	delete(f.m, id)
	f.mu.Unlock()
	for fl := range fs {
		fl.cancel(errCut)
	}
	return len(fs)
}
