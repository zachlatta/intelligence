package webtest

import (
	"context"
	"strings"
	"sync"
	"testing"

	"github.com/zachlatta/intelligence/internal/hostwatch"
	"github.com/zachlatta/intelligence/internal/webpush"
)

type NoticeRecorder struct {
	mu      sync.Mutex
	notices []hostwatch.Notice
}

func (r *NoticeRecorder) Notify(_ context.Context, n hostwatch.Notice) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.notices = append(r.notices, n)
	return nil
}

func (r *NoticeRecorder) Snapshot() []hostwatch.Notice {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := make([]hostwatch.Notice, len(r.notices))
	copy(out, r.notices)
	return out
}

type PushRecorder struct {
	Mu   sync.Mutex
	Msgs []webpush.Message
}

func (s *PushRecorder) SendAccount(_ context.Context, _ int64, msg webpush.Message) (int, int, error) {
	s.Mu.Lock()
	defer s.Mu.Unlock()
	s.Msgs = append(s.Msgs, msg)
	return 1, 0, nil
}

func WantAll(t *testing.T, what, text string, want ...string) {
	t.Helper()
	for _, w := range want {
		if !strings.Contains(text, w) {
			t.Errorf("%s lacks %q:\n%s", what, w, text)
		}
	}
}
