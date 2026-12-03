package hostclient

import (
	"context"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"
)

// GitHubVisibility says whether a GitHub origin is public or private by asking GitHub with no
// credentials (base is https://github.com): a public repository answers, a private one is not found
// to anyone signed out. Any other answer, no answer, and an origin not on GitHub are unknown ("").
func GitHubVisibility(client *http.Client, base string) func(ctx context.Context, origin string) string {
	return func(ctx context.Context, origin string) string {
		slug := githubSlug(origin)
		if slug == "" {
			return ""
		}
		ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
		defer cancel()
		req, err := http.NewRequestWithContext(ctx, http.MethodHead, strings.TrimRight(base, "/")+"/"+slug, nil)
		if err != nil {
			return ""
		}
		resp, err := client.Do(req)
		if err != nil {
			return ""
		}
		resp.Body.Close()
		switch resp.StatusCode {
		case http.StatusOK:
			return "public"
		case http.StatusNotFound:
			return "private"
		}
		return ""
	}
}

// githubSlug is owner/name of a github.com origin (HTTPS, SSH or scp-like), or "".
func githubSlug(origin string) string {
	o := strings.TrimSpace(origin)
	host := ""
	if u, err := url.Parse(o); err == nil && u.Host != "" {
		host = u.Hostname()
	} else if at, rest, ok := strings.Cut(o, "@"); ok && !strings.Contains(at, "/") {
		host, _, _ = strings.Cut(rest, ":")
	}
	if !strings.EqualFold(host, "github.com") {
		return ""
	}
	slug := parseRepoSlug(o)
	if owner, name, ok := strings.Cut(slug, "/"); !ok || owner == "" || name == "" || strings.ContainsAny(slug, " ?#") {
		return ""
	}
	return slug
}

// Visibility lookups are kept this long: a repository rarely changes visibility, and an unknown
// one (GitHub busy or unreachable) is asked again sooner.
const (
	visibilityKnownTTL   = 12 * time.Hour
	visibilityUnknownTTL = 30 * time.Minute
)

type visibilityEntry struct {
	value string
	at    time.Time
}

// visibilityCache keeps each origin's visibility for a while, and asks for one at a time.
type visibilityCache struct {
	mu       sync.Mutex
	entries  map[string]visibilityEntry
	inflight map[string]chan struct{}
}

func (w *Watcher) visibilities() *visibilityCache {
	w.visOnce.Do(func() {
		w.visibility = &visibilityCache{entries: map[string]visibilityEntry{}, inflight: map[string]chan struct{}{}}
	})
	return w.visibility
}

func (c *visibilityCache) cached(origin string) (string, bool) {
	e, ok := c.entries[origin]
	if !ok {
		return "", false
	}
	ttl := visibilityKnownTTL
	if e.value == "" {
		ttl = visibilityUnknownTTL
	}
	return e.value, time.Since(e.at) < ttl
}

// start asks for origin's visibility on its own goroutine, unless that is under way, and returns
// a channel closed when it is known. c.mu is held.
func (c *visibilityCache) start(origin string, lookup func(context.Context, string) string) chan struct{} {
	if ch, ok := c.inflight[origin]; ok {
		return ch
	}
	ch := make(chan struct{})
	c.inflight[origin] = ch
	go func() {
		v := lookup(context.Background(), origin)
		c.mu.Lock()
		c.entries[origin] = visibilityEntry{value: v, at: time.Now()}
		delete(c.inflight, origin)
		c.mu.Unlock()
		close(ch)
	}()
	return ch
}

// peek is origin's visibility as last known, never waiting: a lookup due starts in the background,
// so a report is never held up by GitHub.
func (c *visibilityCache) peek(origin string, lookup func(context.Context, string) string) string {
	c.mu.Lock()
	defer c.mu.Unlock()
	v, fresh := c.cached(origin)
	if !fresh {
		c.start(origin, lookup)
	}
	return v
}

// get is origin's visibility, waiting (until ctx ends) for a lookup that is due.
func (c *visibilityCache) get(ctx context.Context, origin string, lookup func(context.Context, string) string) string {
	c.mu.Lock()
	v, fresh := c.cached(origin)
	if fresh {
		c.mu.Unlock()
		return v
	}
	ch := c.start(origin, lookup)
	c.mu.Unlock()
	select {
	case <-ch:
	case <-ctx.Done():
		return v
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	v, _ = c.cached(origin)
	return v
}
