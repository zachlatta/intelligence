package runner

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

func imageFile(image string) string {
	return "version: 1\nservices: [{name: postgres, image: " + image + "}]\n"
}

// Docker's own words for each fault (29.10), with the image's name and digest in them.
func pullError(image, words string) error {
	name, digest, _ := strings.Cut(image, "@")
	host, path, _ := strings.Cut(name, "/")
	return errors.New("docker --config /tmp/x: exit status 1: Error response from daemon: unknown: failed to resolve reference \"" + image +
		"\": " + strings.ReplaceAll(words, "<url>", "https://"+host+"/v2/"+path+"/manifests/"+digest))
}

func TestPassingPullFaults(t *testing.T) {
	t.Parallel()
	digest := "@sha256:" + strings.Repeat("5", 60) + "0429"
	for words, passing := range map[string]bool{
		"unexpected status from HEAD request to <url>: 429 Too Many Requests":                                                                     true,
		"toomanyrequests: You have reached your unauthenticated pull rate limit":                                                                  true,
		"unexpected status from HEAD request to <url>: 500 Internal Server Error":                                                                 true,
		"unexpected status from GET request to <url>: 503 Service Unavailable":                                                                    true,
		"failed to authorize: failed to fetch anonymous token: unexpected status from GET request to https://auth.example/t?x=1: 502 Bad Gateway": true,
		"failed to do request: Head \"<url>\": dial tcp 203.0.113.9:443: connect: connection refused":                                             true,
		"failed to do request: Head \"<url>\": dial tcp: lookup registry.example on 127.0.0.53:53: no such host":                                  true,
		"failed to do request: Head \"<url>\": net/http: TLS handshake timeout":                                                                   true,
		"failed to do request: Head \"<url>\": dial tcp 203.0.113.9:443: i/o timeout":                                                             true,
		"httpReadSeeker: failed open: failed to do request: Get \"<url>\": EOF":                                                                   true,
		"context deadline exceeded":                                true,
		"read tcp 203.0.113.9:443: read: connection reset by peer": true,

		"unexpected status from HEAD request to <url>: 401 Unauthorized":                                                                    false,
		"unexpected status from HEAD request to <url>: 403 Forbidden":                                                                       false,
		"failed to authorize: failed to fetch anonymous token: unexpected status from GET request to https://auth.example/t: 403 Forbidden": false,
		"not found":                          false,
		"error from registry: denied":        false,
		"error from registry: unauthorized":  false,
		"manifest unknown: manifest unknown": false,
		"pull access denied for acme/x, repository does not exist or may require 'docker login'": false,
		"write /var/lib/docker/tmp/x: no space left on device":                                   false,
		"": false,
	} {
		// A name that has the words in it, and a digest that has the numbers, say nothing.
		for _, name := range []string{"docker.io/library/postgres", "ghcr.io/acme/not-found-denied", "ghcr.io/acme/timeout-eof/503"} {
			if got := passingPullFault(pullError(name+digest, words).Error(), name+digest); got != passing {
				t.Errorf("%s of %s: passing %v, want %v", words, name, got, passing)
			}
		}
	}
}

// A pull that meets a passing fault is tried again a few times; the start goes on when one works, and
// fails with the last fault when none does. A private or missing image fails at once.
func TestServiceImagePullsAreRetried(t *testing.T) {
	t.Parallel()
	limited := pullError(pgImage, "unexpected status from HEAD request to <url>: 429 Too Many Requests")
	reset := pullError(pgImage, "read: connection reset by peer")
	for name, tc := range map[string]struct {
		errs  []error
		pulls int
		want  string // in the start's error; "" for none
	}{
		"one that passes":     {[]error{limited, reset}, 3, ""},
		"one that does not":   {[]error{limited, reset, limited}, 3, "tried 3 times"},
		"a private image":     {[]error{pullError(pgImage, "error from registry: unauthorized")}, 1, "unauthorized"},
		"a missing image":     {[]error{pullError(pgImage, "not found")}, 1, "not found"},
		"private after a 503": {[]error{pullError(pgImage, "x: 503 Service Unavailable"), pullError(pgImage, "error from registry: denied")}, 2, "denied"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			rig, eng := newServiceRig(t)
			eng.pullErrs = tc.errs
			repo, _ := repoWith(t, map[string]string{EnvironmentFile: imageFile(pgImage)})
			_, err := rig.m.Create(t.Context(), envSpec(repo, 0))
			if eng.pulls() != tc.pulls {
				t.Errorf("%d pulls, want %d", eng.pulls(), tc.pulls)
			}
			if tc.want == "" {
				if err != nil {
					t.Fatal(err)
				}
				return
			}
			if err == nil || !IsEnvironmentFailure(err.Error()) || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("create: %v", err)
			}
			if got := rig.m.publicImages(); len(got) != 0 {
				t.Errorf("recorded %+v", got)
			}
			if got := eng.left(); len(got) != 0 {
				t.Errorf("left %v", got)
			}
		})
	}
}

// A start that is stopped while it waits to try again stops then.
func TestAPullWaitingToTryAgainStopsWithTheStart(t *testing.T) {
	t.Parallel()
	rig, eng := newServiceRig(t)
	rig.cfg.PullWaits = []time.Duration{time.Hour}
	rig.restart(t)
	eng.pullErr = pullError(pgImage, "context deadline exceeded")
	repo, _ := repoWith(t, map[string]string{EnvironmentFile: imageFile(pgImage)})
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	go func() { waitFor(t, "pull", func() bool { return eng.pulls() == 1 }); cancel() }()
	if _, err := rig.m.Create(ctx, envSpec(repo, 0)); !errors.Is(err, context.Canceled) {
		t.Fatalf("create: %v", err)
	}
}

// An image pulled as anyone could, and still there, is not asked for again, by a host client that
// restarted either. One that is only there, from whatever pull, is not taken on trust, and neither is
// a record that is not one.
func TestAPublicImageIsPulledOnce(t *testing.T) {
	t.Parallel()
	rig, eng := newServiceRig(t)
	eng.images[pgImage] = true // the host has it already, from a pull with its own login, say
	repo, _ := repoWith(t, map[string]string{EnvironmentFile: imageFile(pgImage)})
	record := filepath.Join(rig.cfg.StateDir, publicImagesName)
	gen := 0
	start := func(what string, want int) {
		t.Helper()
		if _, err := rig.m.Create(t.Context(), envSpec(repo, gen)); err != nil {
			t.Fatal(err)
		}
		gen++
		if eng.pulls() != want {
			t.Fatalf("%s: %d pulls in all, want %d", what, eng.pulls(), want)
		}
	}
	start("the first start", 1)
	start("the next", 1)
	rig.restart(t)
	start("after a restart", 1)
	if fi, err := os.Lstat(record); err != nil || fi.Mode().Perm() != 0o600 || !fi.Mode().IsRegular() {
		t.Fatalf("the record: %v %v", fi, err)
	}
	delete(eng.images, pgImage)
	start("the image gone", 2)
	good, err := os.ReadFile(record)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(record, []byte(`[{"image":`), 0o600); err != nil {
		t.Fatal(err)
	}
	start("a damaged record", 3)
	elsewhere := filepath.Join(t.TempDir(), "elsewhere")
	if err := os.WriteFile(elsewhere, good, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := errors.Join(os.Remove(record), os.Symlink(elsewhere, record)); err != nil {
		t.Fatal(err)
	}
	start("a record that is a symlink", 4)
	if b, _ := os.ReadFile(elsewhere); string(b) != string(good) {
		t.Error("the symlink was written through")
	}
	start("the record it wrote in its place", 4)
}

// One image can be named with a tag or without, and Docker's own with library/ or without: it is one
// in the record. A start with one name keeps it, however long ago the other was used, and none of them
// is pulled twice.
func TestAnImagesNamesAreOneInTheRecord(t *testing.T) {
	t.Parallel()
	_, digest, _ := strings.Cut(pgImage, "@")
	other := "ghcr.io/acme/postgres@" + digest // the same content elsewhere is not the same image
	for _, first := range []string{pgImage, "docker.io/library/postgres:18@" + digest, "docker.io/postgres:18@" + digest} {
		for _, next := range []string{pgImage, "docker.io/library/postgres:18-bookworm@" + digest, "docker.io/postgres@" + digest} {
			rig, eng := newServiceRig(t)
			clock := time.Now()
			rig.cfg.Now = func() time.Time { return clock }
			rig.restart(t)
			r := &run{st: state{RunID: startRun}}
			for _, image := range []string{first, other} {
				if err := rig.m.pullService(t.Context(), r, eng, image); err != nil {
					t.Fatal(err)
				}
			}
			clock = clock.Add(unusedImageAge + time.Hour)
			// As Docker has it: whichever name the image was pulled by, the others find it.
			eng.images[next] = true
			if err := rig.m.pullService(t.Context(), r, eng, next); err != nil {
				t.Fatal(err)
			}
			rig.m.pruneServiceImages(t.Context())
			got := rig.m.publicImages()
			if len(got) != 1 || got[0].Image != pgImage || !got[0].UsedAt.Equal(clock) || !eng.HasImage(t.Context(), next) {
				t.Errorf("%s, then %s: recorded %+v, still there %v", first, next, got, eng.HasImage(t.Context(), next))
			}
			if eng.pulls() != 2 {
				t.Errorf("%s, then %s: %d pulls", first, next, eng.pulls())
			}
		}
	}
}

func TestTheImageRecordIsBounded(t *testing.T) {
	t.Parallel()
	rig, _ := newServiceRig(t)
	now := time.Now().UTC().Truncate(time.Second)
	var all []publicImage
	for i := range maxPublicImages + 10 {
		all = append(all, publicImage{Image: fmt.Sprintf("docker.io/acme/x%d@sha256:%064d", i, i), UsedAt: now.Add(-time.Duration(i) * time.Hour)})
	}
	all = append(all, publicImage{Image: "--privileged", UsedAt: now})
	rig.m.savePublicImages(slices.Clone(all))
	rig.m.notePublicImage(pgImage, true)
	got := rig.m.publicImages()
	if len(got) != maxPublicImages || got[0].Image != pgImage || got[1].Image != all[0].Image {
		t.Fatalf("%d kept, first %+v", len(got), got[:2])
	}
}

// What this feature brought to the disk goes a week after a service last started with it, unless
// something uses it. An image the host had before is never touched.
func TestUnusedServiceImagesAreRemoved(t *testing.T) {
	t.Parallel()
	rig, eng := newServiceRig(t)
	now := time.Now().UTC()
	clock := now
	rig.cfg.Now = func() time.Time { return clock }
	rig.restart(t)
	image := func(c string) string { return "docker.io/acme/" + c + "@sha256:" + strings.Repeat(c, 64) }
	old, had, used, recent := image("a"), image("b"), image("c"), image("d")
	for _, i := range []string{old, had, used, recent} {
		eng.images[i] = true
	}
	eng.inUse[used] = true
	past := now.Add(-unusedImageAge - time.Hour)
	b, _ := json.Marshal([]publicImage{{old, past, past, true}, {had, past, past, false}, {used, past, past, true}, {recent, past, now.Add(-time.Hour), true}})
	if err := os.WriteFile(filepath.Join(rig.cfg.StateDir, publicImagesName), b, 0o600); err != nil {
		t.Fatal(err)
	}
	left := func() string {
		var out []string
		for _, i := range []string{old, had, used, recent, pgImage} {
			if eng.HasImage(t.Context(), i) {
				out = append(out, i[len("docker.io/"):len("docker.io/acme/a")])
			}
		}
		return strings.Join(out, " ")
	}
	if err := rig.m.Resume(t.Context()); err != nil { // the host client starts
		t.Fatal(err)
	}
	if got := left(); got != "acme/b acme/c acme/d" {
		t.Fatalf("left %s", got)
	}
	if got := rig.m.publicImages(); len(got) != 3 {
		t.Fatalf("the record still has %+v", got)
	}
	// A start with one keeps it for another week.
	clock = now.Add(unusedImageAge)
	repo, _ := repoWith(t, map[string]string{EnvironmentFile: imageFile(recent)})
	if _, err := rig.m.Create(t.Context(), envSpec(repo, 0)); err != nil {
		t.Fatal(err)
	}
	delete(eng.inUse, used)
	clock = clock.Add(time.Hour)
	rig.m.pruneServiceImages(t.Context())
	if got := left(); got != "acme/b acme/d" {
		t.Fatalf("a week on, left %s", got)
	}
}
