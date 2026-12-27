package testcapacity

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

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
		{"intelligence-gotmp-old", old}, {"intelligence-gotmp-young", young}, {"other-old", old}, {"my-intelligence-gotmp-old", old},
	} {
		dir := filepath.Join(disk, d.name)
		if err := os.MkdirAll(filepath.Join(dir, "go-build1"), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.Chtimes(dir, d.at, d.at); err != nil {
			t.Fatal(err)
		}
	}
	file, link := filepath.Join(disk, "intelligence-gotmp-file"), filepath.Join(disk, "intelligence-gotmp-link")
	if err := os.WriteFile(file, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(file, old, old); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(disk, "other-old"), link); err != nil {
		t.Fatal(err)
	}
	made, err := goTempDir("", "/mem", []string{disk}, func(path string) bool { return path == "/mem" })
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
	want := []string{"intelligence-gotmp-young", "intelligence-gotmp-file", "intelligence-gotmp-link", "other-old",
		"my-intelligence-gotmp-old", filepath.Base(made)}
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
		{map[string]string{"XDG_CACHE_HOME": "/srv/cache", "HOME": "/srv/someone"}, []string{"/srv/cache", "/var/tmp"}},
		{map[string]string{"HOME": "/srv/someone"}, []string{"/srv/someone/.cache", "/var/tmp"}},
		{map[string]string{"XDG_CACHE_HOME": "relative", "HOME": "/srv/someone"}, []string{"/srv/someone/.cache", "/var/tmp"}},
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
