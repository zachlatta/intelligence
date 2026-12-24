package runner

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"
)

// The images of a run's services (services.go). Which ones this host has pulled as anyone could, with
// no login, is kept in its state directory, which no container is given: a host client that restarts
// does not ask a registry again for one the host still has (registries limit how often an address
// may), and what this feature brought to the disk can be taken off it again.

const (
	publicImagesName = "public-images.json"
	maxPublicImages  = 256
	maxImagesFile    = 256 << 10
	// unusedImageAge is how long after its last start with a service an image this feature pulled stays.
	unusedImageAge = 7 * 24 * time.Hour
)

// defaultPullWaits are the waits between tries of a pull that met a passing fault.
var defaultPullWaits = []time.Duration{2 * time.Second, 5 * time.Second, 15 * time.Second}

type publicImage struct {
	Image    string    `json:"image"` // imageKey
	PulledAt time.Time `json:"pulledAt"`
	UsedAt   time.Time `json:"usedAt"`
	// Fetched: the host did not have the image before this feature pulled it, so it may remove it.
	Fetched bool `json:"fetched"`
}

// imageKey is the one name the record has an image under, name@digest with no tag: beside a digest a
// tag says nothing, and docker.io/postgres is docker.io/library/postgres. Docker finds the image by any
// of them, and removes it for all.
func imageKey(image string) string {
	name, digest, _ := strings.Cut(image, "@")
	if slash, colon := strings.LastIndexByte(name, '/'), strings.LastIndexByte(name, ':'); colon > slash {
		name = name[:colon]
	}
	if own, ok := strings.CutPrefix(name, "docker.io/"); ok && !strings.Contains(own, "/") {
		name = "docker.io/library/" + own
	}
	return name + "@" + digest
}

// publicImages reads the record; the caller holds m.images. One that is missing, damaged or not a
// regular file is an empty one: its images are pulled again, and none is removed.
func (m *Manager) publicImages() []publicImage {
	root, err := os.OpenRoot(m.cfg.StateDir)
	if err != nil {
		return []publicImage{}
	}
	defer func() { _ = root.Close() }()
	b, err := readRootRegularBounded(root, publicImagesName, maxImagesFile)
	var all []publicImage
	if err != nil || json.Unmarshal([]byte(b), &all) != nil {
		return []publicImage{}
	}
	return slices.DeleteFunc(all, func(i publicImage) bool { return !serviceImageRE.MatchString(i.Image) })
}

// savePublicImages writes the record, the latest used maxPublicImages of it; the caller holds m.images.
func (m *Manager) savePublicImages(all []publicImage) {
	slices.SortStableFunc(all, func(a, b publicImage) int { return b.UsedAt.Compare(a.UsedAt) })
	b, err := json.Marshal(all[:min(len(all), maxPublicImages)])
	if err == nil {
		err = writeFileAtomic(filepath.Join(m.cfg.StateDir, publicImagesName), b, 0o600)
	}
	if err != nil {
		m.cfg.Logf("runner: recording the services' images: %v", err)
	}
}

// usePublicImage reports whether the host has image from a public pull, and marks it used now, which
// keeps it from pruneServiceImages.
func (m *Manager) usePublicImage(ctx context.Context, eng ServiceEngine, image string) (public, has bool) {
	m.images.Lock()
	defer m.images.Unlock()
	has = eng.HasImage(ctx, image)
	all := m.publicImages()
	key := imageKey(image)
	i := slices.IndexFunc(all, func(p publicImage) bool { return p.Image == key })
	if i < 0 {
		return false, has
	}
	all[i].UsedAt = m.now().UTC()
	m.savePublicImages(all)
	return has, has
}

func (m *Manager) notePublicImage(image string, fetched bool) {
	m.images.Lock()
	defer m.images.Unlock()
	now := m.now().UTC()
	all := m.publicImages()
	key := imageKey(image)
	if i := slices.IndexFunc(all, func(p publicImage) bool { return p.Image == key }); i >= 0 {
		all[i].PulledAt, all[i].UsedAt, all[i].Fetched = now, now, all[i].Fetched || fetched
	} else {
		all = append(all, publicImage{Image: key, PulledAt: now, UsedAt: now, Fetched: fetched})
	}
	m.savePublicImages(all)
}

// pullService gets a service's image, unless the host has it from a public pull. A passing fault of
// the registry's or the network's is tried again a few times; an image that is private or does not
// exist is not.
func (m *Manager) pullService(ctx context.Context, r *run, eng ServiceEngine, image string) error {
	public, had := m.usePublicImage(ctx, eng, image)
	if public {
		return nil
	}
	waits := m.cfg.PullWaits
	for try := 1; ; try++ {
		err := eng.PullPublic(ctx, image)
		switch {
		case err == nil:
			m.notePublicImage(image, !had)
			m.pruneServiceImages(ctx)
			return nil
		case ctx.Err() != nil:
			return ctx.Err()
		case !passingPullFault(err.Error(), image):
			return err
		case try > len(waits):
			return fmt.Errorf("tried %d times: %w", try, err)
		}
		m.cfg.Logf("runner: run %s: pulling %s, try %d: %v", r.st.RunID, image, try, err)
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(waits[try-1]):
		}
		if err := m.stillStarting(r); err != nil {
			return err
		}
	}
}

var (
	pullNoiseRE   = regexp.MustCompile(`https?://[^\s"]*[^\s":]|sha256:[0-9a-f]+`)
	pullLimitedRE = regexp.MustCompile(`(?i)too ?many ?requests|rate limit|: 429\b`)
	pullRefusedRE = regexp.MustCompile(`(?i)\bunauthorized\b|\bdenied\b|\bforbidden\b|authentication required|: 40[134]\b|` +
		`\bnot found\b|does not exist|(?:manifest|name) unknown|no matching manifest|invalid reference`)
	pullPassingRE = regexp.MustCompile(`(?i)time(?:d )?-?out|deadline exceeded|connection (?:refused|reset|closed)|broken pipe|\bEOF\b|` +
		`no such host|name resolution|server misbehaving|(?:network|host) is unreachable|no route to host|: 5\d\d\b`)
)

// passingPullFault reports whether msg, docker's error for a pull of image, is a fault that may pass:
// a limit on requests, a server's error or the network's. What names the image is left out of
// it first, for a repository chooses that. Anything unknown, a full disk say, is not one.
func passingPullFault(msg, image string) bool {
	name, _, _ := strings.Cut(image, "@")
	msg = pullNoiseRE.ReplaceAllString(msg, "")
	for _, n := range []string{name, strings.TrimPrefix(name, "docker.io/library/"), strings.TrimPrefix(name, "docker.io/")} {
		msg = strings.ReplaceAll(msg, n, "")
	}
	return pullLimitedRE.MatchString(msg) || (!pullRefusedRE.MatchString(msg) && pullPassingRE.MatchString(msg))
}

// pruneServiceImages removes the images this feature brought to the host that no service has started
// with for unusedImageAge and nothing else uses.
func (m *Manager) pruneServiceImages(ctx context.Context) {
	eng, ok := m.cfg.Engine.(ServiceEngine)
	if !ok {
		return
	}
	ctx, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	m.images.Lock()
	defer m.images.Unlock()
	all := m.publicImages()
	n := len(all)
	all = slices.DeleteFunc(all, func(i publicImage) bool {
		if !i.Fetched || m.now().Sub(i.UsedAt) < unusedImageAge {
			return false
		}
		gone, err := eng.RemoveUnusedImage(ctx, i.Image)
		if err != nil {
			m.cfg.Logf("runner: removing the unused image %s: %v", i.Image, err)
		}
		return gone
	})
	if len(all) != n {
		m.savePublicImages(all)
	}
}

// RemoveUnusedImage removes image and reports whether the host is without it. It leaves one that a
// container uses, running or not, and one with any other name: docker takes a tag away with the
// digest it stands for.
func (d Docker) RemoveUnusedImage(ctx context.Context, image string) (gone bool, err error) {
	out, err := d.cmd(ctx, "image", "inspect", "--format", "{{.Id}}{{range .RepoTags}} {{.}}{{end}}{{range .RepoDigests}} {{.}}{{end}}", image)
	if err != nil {
		if strings.Contains(err.Error(), "No such image") {
			return true, nil
		}
		return false, err
	}
	names := strings.Fields(string(out))
	if len(names) == 0 {
		return false, nil
	}
	_, digest, _ := strings.Cut(image, "@")
	id, names := names[0], names[1:]
	for _, n := range names {
		if n != names[0] || !strings.HasSuffix(n, "@"+digest) {
			return false, nil
		}
	}
	if out, err = d.cmd(ctx, "ps", "-aq", "--filter", "ancestor="+id); err != nil || len(strings.Fields(string(out))) > 0 {
		return false, err
	}
	// Not forced: docker refuses, too, when a container has come to use it meanwhile.
	if _, err := d.cmd(ctx, "image", "rm", image); err != nil && !strings.Contains(err.Error(), "No such image") {
		return false, err
	}
	return true, nil
}
