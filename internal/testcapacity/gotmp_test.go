package testcapacity

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

func TestGoTempDirFitsUnixSockets(t *testing.T) {
	t.Parallel()
	// Use a real generated basename even on hosts where /var/tmp is read-only.
	made, err := goTempDir("", "/mem", []string{t.TempDir()}, func(path string) bool { return path == "/mem" })
	if err != nil {
		t.Fatal(err)
	}
	// t.TempDir adds the test name, up to ten random digits and a sequence number.
	// dbtest gives its isolated Postgres socket a separate short directory.
	for _, base := range diskDirs(func(string) string { return "/srv/user1/.cache" }) {
		for _, suffix := range []string{
			"TestSuperviseWithoutClaudeModelsLeavesPaseosConfig4294967295/001/io/paseo.sock",
			"TestBotCLIInsideABotContainerUsesTheAgentSocket4294967295/001/agent.sock",
			"TestComposedSoleGrantRevocationStopsTheNextRequest4294967295/001/b.sock",
			"TestListenMakesAPrivateSocket4294967295/001/run/broker.sock",
			"pgsock-4294967295/.s.PGSQL.65535",
		} {
			path := filepath.Join(base, filepath.Base(made), suffix)
			if len(path) > 107 {
				t.Errorf("Unix socket path is %d bytes, Linux allows 107: %s", len(path), path)
			}
		}
	}
}

func TestGoTempSweepsBothLocations(t *testing.T) {
	t.Parallel()
	dirs := []string{t.TempDir(), t.TempDir()}
	now := time.Now()
	old := now.Add(-25 * time.Hour)
	cases := []struct {
		name string
		mode os.FileMode
		at   time.Time
		keep bool
	}{
		{"igt-ABC234", 0o700, old, false},
		{"intelligence-gotmp-123456", 0o700, old, false},
		{"intelligence-gotmp-custom", 0o700, old, true},
		{"intelligence-gotmp-123456extra", 0o700, old, true},
		{"igt-BACKUP", 0o700, old, true},
		{"igt-LINKED", 0o700, old, true},
		{"igt-SUBDIR", 0o700, old, true},
		{"igt-DEF567", 0o700, now, true},
		{"igt-project", 0o700, old, true},
		{"igt-ABC567", 0o755, old, true},
	}
	for _, dir := range dirs {
		for _, tc := range cases {
			path := filepath.Join(dir, tc.name)
			if err := os.Mkdir(path, 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.Chmod(path, tc.mode); err != nil {
				t.Fatal(err)
			}
			marker := filepath.Join(path, ".intelligence-gotmp")
			switch tc.name {
			case "igt-LINKED":
				if err := os.Symlink(filepath.Join(dir, "igt-DEF567", ".intelligence-gotmp"), marker); err != nil {
					t.Fatal(err)
				}
			case "igt-SUBDIR":
				if err := os.Mkdir(marker, 0o700); err != nil {
					t.Fatal(err)
				}
			case "igt-ABC234", "igt-DEF567", "igt-ABC567":
				if err := os.WriteFile(marker, nil, 0o600); err != nil {
					t.Fatal(err)
				}
			}
			if err := os.Chtimes(path, tc.at, tc.at); err != nil {
				t.Fatal(err)
			}
		}
	}
	// Simulate another user's sweep without requiring root to chown the fixtures.
	sweepGoTemps(dirs, now, os.Geteuid()+1)
	for _, dir := range dirs {
		if entries, err := os.ReadDir(dir); err != nil || len(entries) != len(cases) {
			t.Fatalf("another user's sweep left %v (%v)", entries, err)
		}
	}
	if _, err := goTempDir("", "/mem", dirs, func(path string) bool { return path == "/mem" }); err != nil {
		t.Fatal(err)
	}
	for _, dir := range dirs {
		for _, tc := range cases {
			path := filepath.Join(dir, tc.name)
			keep := tc.keep || (dir == dirs[0] && tc.name == "intelligence-gotmp-123456")
			if _, err := os.Lstat(path); (keep && err != nil) || (!keep && !os.IsNotExist(err)) {
				t.Errorf("%s: keep=%t, stat error %v", path, keep, err)
			}
		}
	}
}

func staleLegacyGoTemp(t *testing.T, dir string) string {
	t.Helper()
	path := filepath.Join(dir, "intelligence-gotmp-123456")
	if err := os.Mkdir(path, 0o700); err != nil {
		t.Fatal(err)
	}
	old := time.Now().Add(-25 * time.Hour)
	if err := os.Chtimes(path, old, old); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestGoTempCacheAliasDoesNotSweepSharedLegacyNames(t *testing.T) {
	t.Parallel()
	shared := t.TempDir()
	cache := filepath.Join(t.TempDir(), "cache")
	if err := os.Symlink(shared, cache); err != nil {
		t.Fatal(err)
	}
	path := staleLegacyGoTemp(t, shared)
	if _, err := goTempDir("", "/mem", []string{shared, cache}, func(path string) bool { return path == "/mem" }); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(path); err != nil {
		t.Fatal(err)
	}
}

func TestGoTempSweepStaysInOpenedCache(t *testing.T) {
	t.Parallel()
	shared, cache := t.TempDir(), t.TempDir()
	keep, remove := staleLegacyGoTemp(t, shared), staleLegacyGoTemp(t, cache)
	link := filepath.Join(t.TempDir(), "link")
	if err := os.Symlink(cache, link); err != nil {
		t.Fatal(err)
	}
	root, err := os.OpenRoot(link)
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	if err := os.Remove(link); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(shared, link); err != nil {
		t.Fatal(err)
	}
	removeOldGoTemps(root, time.Now(), os.Geteuid(), true)
	if _, err := os.Stat(keep); err != nil {
		t.Errorf("sweep followed the replacement link: %v", err)
	}
	if _, err := os.Stat(remove); !os.IsNotExist(err) {
		t.Errorf("stale entry in opened cache: %v", err)
	}
}

func TestGoTempCacheSymlinkParent(t *testing.T) {
	t.Parallel()
	for _, alias := range []bool{false, true} {
		name := "separate cache"
		if alias {
			name = "alias of shared directory"
		}
		t.Run(name, func(t *testing.T) {
			shared, cache := t.TempDir(), t.TempDir()
			keep, stale := staleLegacyGoTemp(t, shared), staleLegacyGoTemp(t, cache)
			target := cache
			if alias {
				target = shared
			}
			sub := filepath.Join(target, "sub")
			if err := os.Mkdir(sub, 0o700); err != nil {
				t.Fatal(err)
			}
			link := filepath.Join(shared, "link")
			if err := os.Symlink(sub, link); err != nil {
				t.Fatal(err)
			}
			// Keep the .. for the kernel to resolve after following link.
			dirs := diskDirs(func(string) string { return link + "/.." })
			dirs[0] = shared
			made, err := goTempDir("", "/mem", dirs, func(path string) bool {
				return path == "/mem" || (!alias && path == shared)
			})
			if err != nil {
				t.Fatal(err)
			}
			if _, err := os.Stat(keep); err != nil {
				t.Errorf("shared directory lost its legacy name: %v", err)
			}
			if !alias {
				if _, err := os.Stat(stale); !os.IsNotExist(err) {
					t.Errorf("stale cache directory was not removed: %v", err)
				}
				if _, err := os.Stat(filepath.Join(cache, filepath.Base(made), goTempMarker)); err != nil {
					t.Errorf("created %q outside the resolved cache: %v", made, err)
				}
			}
		})
	}
}

func TestGoTempDir(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	mem, disk, other := filepath.Join(root, "mem"), filepath.Join(root, "disk"), filepath.Join(root, "other")
	file := filepath.Join(root, "file")
	if err := os.WriteFile(file, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	inMem := func(path string) bool { return strings.HasPrefix(path, mem) }
	for _, tc := range []struct {
		name, set, tmp string
		dirs           []string
		want           string // the directory it is made in; "" for none
		wantErr        bool
	}{
		{"memory", "", mem, []string{disk, other}, disk, false},
		{"the caller's own", "/srv/tmp", mem, []string{disk}, "", false},
		{"already on disk", "", disk, []string{other}, "", false},
		{"the first is in memory", "", mem, []string{filepath.Join(mem, "cache"), other}, other, false},
		{"the first cannot be made", "", mem, []string{filepath.Join(file, "cache"), other}, other, false},
		{"all in memory", "", mem, []string{mem}, "", true},
		{"none can be made", "", mem, []string{filepath.Join(file, "cache")}, "", true},
	} {
		got, err := goTempDir(tc.set, tc.tmp, tc.dirs, inMem)
		if (err != nil) != tc.wantErr {
			t.Errorf("%s: error %v, want one: %v", tc.name, err, tc.wantErr)
		}
		if tc.want == "" {
			if got != "" {
				t.Errorf("%s: made %s, want none", tc.name, got)
			}
			continue
		}
		if info, err := os.Stat(got); filepath.Dir(got) != tc.want || err != nil || !info.IsDir() {
			t.Errorf("%s: made %q (%v), want a directory in %s", tc.name, got, err, tc.want)
		} else if info.Mode().Perm() != 0o700 {
			t.Errorf("%s: mode %o, want 0700", tc.name, info.Mode().Perm())
		}
		if info, err := os.Lstat(filepath.Join(got, ".intelligence-gotmp")); err != nil || !info.Mode().IsRegular() || info.Mode().Perm() != 0o600 {
			t.Errorf("%s: want a private regular marker, got %v (%v)", tc.name, info, err)
		}
	}
}

// A later run removes what a killed one left more than a day ago, and nothing else.
func TestOldGoTempDirsAreRemoved(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	disk := filepath.Join(root, "disk")
	now := time.Now()
	old, young := now.Add(-25*time.Hour), now.Add(-23*time.Hour)
	for _, d := range []struct {
		name string
		at   time.Time
	}{
		{"intelligence-gotmp-1234", old}, {"intelligence-gotmp-5678", young}, {"other-old", old}, {"my-intelligence-gotmp-1234", old},
	} {
		dir := filepath.Join(disk, d.name)
		if err := os.MkdirAll(filepath.Join(dir, "go-build1"), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.Chtimes(dir, d.at, d.at); err != nil {
			t.Fatal(err)
		}
	}
	file, link := filepath.Join(disk, "intelligence-gotmp-12"), filepath.Join(disk, "intelligence-gotmp-34")
	if err := os.WriteFile(file, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(file, old, old); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(disk, "other-old"), link); err != nil {
		t.Fatal(err)
	}
	// The preferred base need not exist yet when the cache is swept.
	mem := filepath.Join(root, "mem")
	made, err := goTempDir("", mem, []string{mem, disk}, func(path string) bool { return path == mem })
	if err != nil {
		t.Fatal(err)
	}
	entries, err := os.ReadDir(disk)
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, e := range entries {
		got = append(got, e.Name())
	}
	want := []string{"intelligence-gotmp-5678", "intelligence-gotmp-12", "intelligence-gotmp-34", "other-old",
		"my-intelligence-gotmp-1234", filepath.Base(made)}
	slices.Sort(got)
	slices.Sort(want)
	if !slices.Equal(got, want) {
		t.Errorf("%s holds %q, want %q", disk, got, want)
	}
	if _, err := os.Stat(filepath.Join(disk, "other-old", "go-build1")); err != nil {
		t.Errorf("another program's directory was emptied: %v", err)
	}
}

func TestDiskDirs(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		env  map[string]string
		want []string
	}{
		{map[string]string{"XDG_CACHE_HOME": "/srv/cache", "HOME": "/srv/someone"}, []string{"/var/tmp", "/srv/cache"}},
		{map[string]string{"HOME": "/srv/someone"}, []string{"/var/tmp", "/srv/someone/.cache"}},
		{map[string]string{"XDG_CACHE_HOME": "relative", "HOME": "/srv/someone"}, []string{"/var/tmp", "/srv/someone/.cache"}},
		{nil, []string{"/var/tmp"}},
	} {
		if got := diskDirs(func(k string) string { return tc.env[k] }); !slices.Equal(got, tc.want) {
			t.Errorf("diskDirs(%v) = %q, want %q", tc.env, got, tc.want)
		}
	}
}

func TestRemoveGoTemp(t *testing.T) {
	t.Parallel()
	dir := filepath.Join(t.TempDir(), "gotmp")
	if err := os.MkdirAll(filepath.Join(dir, "go-build1", "b001"), 0o755); err != nil {
		t.Fatal(err)
	}
	var out strings.Builder
	removeGoTemp(dir, &out)
	if _, err := os.Stat(dir); !os.IsNotExist(err) || out.Len() > 0 {
		t.Errorf("%s is still there (%v); it said %q", dir, err, out.String())
	}
}
