package runner

import (
	"archive/tar"
	"encoding/base64"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"
)

// tarOf writes an archive of entries as they are, whatever a packer would have made of them.
func tarOf(t *testing.T, entries ...tar.Header) string {
	t.Helper()
	name := filepath.Join(t.TempDir(), "made.tar")
	f, err := os.Create(name)
	if err != nil {
		t.Fatal(err)
	}
	w := tar.NewWriter(f)
	for _, h := range entries {
		body := ""
		if h.Typeflag == tar.TypeReg {
			body = "written"
			h.Size = int64(len(body))
		}
		if h.Mode == 0 {
			h.Mode = 0o755
		}
		if err := w.WriteHeader(&h); err != nil {
			t.Fatal(err)
		}
		if _, err := w.Write([]byte(body)); err != nil {
			t.Fatal(err)
		}
	}
	if err := errors.Join(w.Close(), f.Close()); err != nil {
		t.Fatal(err)
	}
	return name
}

// An archive writes in the directory it is unpacked in and nowhere else, whatever is in it: each of
// these is refused, and nothing outside is made or changed.
func TestAnArchiveCannotWriteOutside(t *testing.T) {
	t.Parallel()
	reg := func(name string, mode int64) tar.Header {
		return tar.Header{Name: name, Typeflag: tar.TypeReg, Mode: mode}
	}
	link := func(name, to string) tar.Header {
		return tar.Header{Name: name, Typeflag: tar.TypeSymlink, Linkname: to}
	}
	for what, entries := range map[string][]tar.Header{
		"a parent":                          {reg("../outside/file", 0)},
		"a parent in the middle":            {reg("a/../../outside/file", 0)},
		"a parent that comes back":          {reg("a/../b", 0)},
		"an absolute path":                  {reg("/outside/file", 0)},
		"an empty name":                     {{Name: "./", Typeflag: tar.TypeDir}},
		"a link to a parent":                {link("up", "../../outside")},
		"an absolute link":                  {link("away", "/outside")},
		"a link to the io directory":        {link("gateway", IODir+"/"+GatewayName)},
		"a link that leaves and comes back": {link("a", "../../../etc/passwd")},
		"a hard link":                       {reg("a", 0), {Name: "b", Typeflag: tar.TypeLink, Linkname: "a"}},
		"a hard link outside":               {{Name: "b", Typeflag: tar.TypeLink, Linkname: "../outside/file"}},
		"a device":                          {{Name: "null", Typeflag: tar.TypeChar, Devmajor: 1, Devminor: 3}},
		"a block device":                    {{Name: "disk", Typeflag: tar.TypeBlock, Devmajor: 8}},
		"a FIFO":                            {{Name: "pipe", Typeflag: tar.TypeFifo}},
		"set-user-id":                       {reg("su", 0o4755)},
		"set-group-id":                      {reg("sg", 0o2755)},
		"a set-group-id directory":          {{Name: "d/", Typeflag: tar.TypeDir, Mode: 0o2755}},
		"a sticky directory":                {{Name: "d/", Typeflag: tar.TypeDir, Mode: 0o1777}},
		"a Git directory":                   {reg(".git/config", 0)},
		"a Git directory deeper":            {reg("a/.git/hooks/post-checkout", 0)},
	} {
		t.Run(what, func(t *testing.T) {
			t.Parallel()
			work := t.TempDir()
			home, outside := filepath.Join(work, "home"), filepath.Join(work, "outside")
			for _, d := range []string{home, outside} {
				if err := os.Mkdir(d, 0o700); err != nil {
					t.Fatal(err)
				}
			}
			if err := os.WriteFile(filepath.Join(outside, "file"), []byte("kept"), 0o600); err != nil {
				t.Fatal(err)
			}
			err := unpackFrom(t, tarOf(t, entries...), home, WorkDir+"/home", setupRoots(WorkDir, "app"))
			if !errors.Is(err, errBadArchive) {
				t.Errorf("unpacked: %v", err)
			}
			if b, err := os.ReadFile(filepath.Join(outside, "file")); err != nil || string(b) != "kept" {
				t.Errorf("the file outside is %q (%v)", b, err)
			}
			for dir, want := range map[string]int{work: 2, outside: 1} {
				if made, _ := os.ReadDir(dir); len(made) != want {
					t.Errorf("%s has %v", dir, made)
				}
			}
		})
	}
}

// Nothing is written through a link: not one of the archive's, which come after every file, nor one
// that the run's checkout has where the archive has a directory. What is there already stays.
func TestAnArchiveWritesThroughNoLink(t *testing.T) {
	t.Parallel()
	work := t.TempDir()
	repo := filepath.Join(work, "app")
	elsewhere := filepath.Join(repo, "elsewhere")
	for _, d := range []string{repo, elsewhere} {
		if err := os.Mkdir(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	if err := errors.Join(os.Symlink("elsewhere", filepath.Join(repo, "tracked")),
		os.Symlink("elsewhere/through", filepath.Join(repo, "tracked-file")),
		os.WriteFile(filepath.Join(repo, "mine"), []byte("the run's"), 0o600)); err != nil {
		t.Fatal(err)
	}
	file := tarOf(t,
		tar.Header{Name: "made", Typeflag: tar.TypeSymlink, Linkname: "elsewhere"},
		tar.Header{Name: "made/through", Typeflag: tar.TypeReg},
		tar.Header{Name: "tracked/through", Typeflag: tar.TypeReg},
		tar.Header{Name: "tracked-file", Typeflag: tar.TypeReg},
		tar.Header{Name: "mine", Typeflag: tar.TypeReg},
		tar.Header{Name: "new", Typeflag: tar.TypeReg})
	if err := unpackFrom(t, file, repo, WorkDir+"/app", setupRoots(WorkDir, "app")); err != nil {
		t.Fatal(err)
	}
	if got, _ := os.ReadDir(elsewhere); len(got) != 0 {
		t.Errorf("written through a link: %v", got)
	}
	if b, _ := os.ReadFile(filepath.Join(repo, "mine")); string(b) != "the run's" {
		t.Errorf("the run's own file became %q", b)
	}
	if b, _ := os.ReadFile(filepath.Join(repo, "new")); string(b) != "written" {
		t.Errorf("the new file is %q", b)
	}
}

func unpackFrom(t *testing.T, file, dir, at string, roots []string) error {
	t.Helper()
	f, err := os.Open(file)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = f.Close() }()
	return unpackTree(t.Context(), f, dir, at, roots, 0)
}

func packed(t *testing.T, dir string, change func(*packing)) (string, error) {
	t.Helper()
	p := packing{from: dir, to: filepath.Join(t.TempDir(), "out.tar"), at: WorkDir + "/home", roots: setupRoots(WorkDir, "app")}
	if change != nil {
		change(&p)
	}
	return p.to, packTree(t.Context(), p)
}

// What setup left comes back as it was: files, modes, times, empty and read-only directories, and links that
// stay in the run's directories or name the image's own programs. Git's directories, special files, set-id
// bits and links to anywhere else do not.
func TestATreeSurvivesItsArchive(t *testing.T) {
	t.Parallel()
	src := t.TempDir()
	writeFiles(t, src, map[string]string{"go/pkg/mod/m@v1/go.mod": "module m\n", "bin/tool": "#!/bin/sh\n", "set": "id\n", "x/.git/config": "[core]\n",
		"cache/vcs/abc/HEAD": "ref\n", "cache/vcs/abc/objects/x": "x", "cache/vcs/abc/refs/y": "y", "cache/kept": "kept\n", ".git": "gitdir: elsewhere\n"})
	when := time.Date(2020, 1, 2, 3, 4, 5, 0, time.UTC)
	if err := errors.Join(
		os.Mkdir(filepath.Join(src, "empty"), 0o750),
		os.Chmod(filepath.Join(src, "bin/tool"), 0o755),
		os.Chmod(filepath.Join(src, "set"), 0o755|os.ModeSetuid),
		os.Symlink("../bin/tool", filepath.Join(src, "empty/tool")),
		os.Symlink("/usr/bin/python3", filepath.Join(src, "python")),
		os.Symlink(WorkDir+"/app/x", filepath.Join(src, "checkout")),
		os.Symlink("/etc/passwd", filepath.Join(src, "passwd")),
		os.Symlink("../../run/intelligence/sock/gateway.json", filepath.Join(src, "token")),
		syscall.Mkfifo(filepath.Join(src, "pipe"), 0o600),
		os.Chtimes(filepath.Join(src, "cache/kept"), when, when),
		os.Chmod(filepath.Join(src, "go/pkg/mod/m@v1/go.mod"), 0o444),
		os.Chmod(filepath.Join(src, "go/pkg/mod/m@v1"), 0o555)); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(filepath.Join(src, "go/pkg/mod/m@v1"), 0o755) })
	file, err := packed(t, src, nil)
	if err != nil {
		t.Fatal(err)
	}
	dst := t.TempDir()
	if err := unpackFrom(t, file, dst, WorkDir+"/home", setupRoots(WorkDir, "app")); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(filepath.Join(dst, "go/pkg/mod/m@v1"), 0o755) })
	var names []string
	if err := filepath.WalkDir(dst, func(p string, _ os.DirEntry, err error) error {
		if rel, _ := filepath.Rel(dst, p); rel != "." {
			names = append(names, rel)
		}
		return err
	}); err != nil {
		t.Fatal(err)
	}
	want := []string{"bin", "bin/tool", "cache", "cache/kept", "cache/vcs", "checkout", "empty", "empty/tool", "go", "go/pkg", "go/pkg/mod",
		"go/pkg/mod/m@v1", "go/pkg/mod/m@v1/go.mod", "python", "set", "x"}
	if !slices.Equal(names, want) {
		t.Errorf("unpacked %v\nwant %v", names, want)
	}
	for name, mode := range map[string]os.FileMode{"bin/tool": 0o755, "set": 0o755, "go/pkg/mod/m@v1/go.mod": 0o444, "go/pkg/mod/m@v1": 0o555 | os.ModeDir, "empty": 0o750 | os.ModeDir} {
		if fi, err := os.Lstat(filepath.Join(dst, name)); err != nil || fi.Mode() != mode {
			t.Errorf("%s: %v (%v), want %v", name, fi, err, mode)
		}
	}
	if fi, err := os.Stat(filepath.Join(dst, "cache/kept")); err != nil || !fi.ModTime().Equal(when) {
		t.Errorf("the file's time: %v (%v)", fi, err)
	}
	if to, _ := os.Readlink(filepath.Join(dst, "python")); to != "/usr/bin/python3" {
		t.Errorf("the link names %q", to)
	}
}

// However a token is cut into writes, it is found, and nothing after it is written.
func TestTheTokenIsFoundAcrossWrites(t *testing.T) {
	t.Parallel()
	const token = "igt_a-token-of-this-build-0123456789"
	text := strings.Repeat("y", 50) + token + strings.Repeat("z", 50)
	write := func(text string, sizes ...int) (string, error) {
		var out strings.Builder
		s := &scanned{w: &out, secrets: tokenForms(token)}
		for i := 0; text != ""; i++ {
			n := min(sizes[min(i, len(sizes)-1)], len(text))
			if _, err := s.Write([]byte(text[:n])); err != nil {
				return out.String(), err
			}
			text = text[n:]
		}
		return out.String(), nil
	}
	for first := 1; first < len(text); first++ { // one cut, at each place
		if out, err := write(text, first, len(text)); !errors.Is(err, errTokenInCopy) || strings.Contains(out, token) {
			t.Errorf("cut at %d: %v", first, err)
		}
	}
	for size := 1; size <= len(token)+1; size++ { // and many, some with none of it at either end
		if out, err := write(text, size); !errors.Is(err, errTokenInCopy) || strings.Contains(out, token) {
			t.Errorf("in writes of %d: %v", size, err)
		}
	}
	clean := strings.Repeat(token[:len(token)-1]+"-", 3)
	if out, err := write(clean, 7); err != nil || out != clean {
		t.Errorf("a text without it: %q %v", out, err)
	}
}

// A tree that has the token anywhere, also deep in a large file, in a name, a link or as a
// login's header has it, makes no archive.
func TestATreeWithTheTokenIsRefused(t *testing.T) {
	t.Parallel()
	const token = "igt_a-token-of-this-build-0123456789"
	pad := strings.Repeat("x", archiveBuffer-len(token)/2)
	for what, make := range map[string]func(dir string) error{
		"in a file":      func(d string) error { return os.WriteFile(filepath.Join(d, "f"), []byte("a "+token+" b"), 0o600) },
		"in a large one": func(d string) error { return os.WriteFile(filepath.Join(d, "f"), []byte(pad+pad+token+pad), 0o600) },
		"at the end":     func(d string) error { return os.WriteFile(filepath.Join(d, "f"), []byte(pad+token), 0o600) },
		"in a file name": func(d string) error { return os.WriteFile(filepath.Join(d, token), nil, 0o600) },
		"in a link":      func(d string) error { return os.Symlink("somewhere/"+token, filepath.Join(d, "l")) },
		"as a login": func(d string) error {
			return os.WriteFile(filepath.Join(d, "f"), []byte("Basic "+base64.StdEncoding.EncodeToString([]byte("run:"+token))), 0o600)
		},
	} {
		dir := t.TempDir()
		if err := make(dir); err != nil {
			t.Fatal(err)
		}
		to, err := packed(t, dir, func(p *packing) { p.secrets = tokenForms(token) })
		if !errors.Is(err, errTokenInCopy) {
			t.Errorf("%s: %v", what, err)
		}
		if exists(to) {
			t.Errorf("%s: the archive is there", what)
		}
		if err != nil && strings.Contains(err.Error(), token) {
			t.Errorf("%s: the error has the token", what)
		}
	}
	clean := t.TempDir()
	if err := os.WriteFile(filepath.Join(clean, "f"), []byte(token[:len(token)-1]+"-"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := packed(t, clean, func(p *packing) { p.secrets = tokenForms(token) }); err != nil {
		t.Errorf("a tree without it: %v", err)
	}
}

// Packing stops as soon as the archive is over what it may take.
func TestAnArchiveOverItsLimitStops(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "f"), []byte(strings.Repeat("x", 3*archiveBuffer)), 0o600); err != nil {
		t.Fatal(err)
	}
	to, err := packed(t, dir, func(p *packing) {
		p.space = func(n int64) error {
			if n > archiveBuffer {
				return errSavedCopyTooBig
			}
			return nil
		}
	})
	if !errors.Is(err, errSavedCopyTooBig) || exists(to) {
		t.Fatalf("packed: %v, there %v", err, exists(to))
	}
}

// What was unpacked is moved into place beside what is there, which stays, and through no link.
func TestASavedSetupIsMovedIntoPlace(t *testing.T) {
	t.Parallel()
	work := t.TempDir()
	from, to, other := filepath.Join(work, "from"), filepath.Join(work, "to"), filepath.Join(work, "other")
	writeFiles(t, from, map[string]string{"mine": "saved", "new": "saved", "dir/new": "saved", "dir/mine": "saved", "ro/x": "saved", "link/through": "saved"})
	writeFiles(t, to, map[string]string{"mine": "own", "dir/mine": "own"})
	if err := errors.Join(os.Mkdir(other, 0o700), os.Symlink("../other", filepath.Join(to, "link")), os.Chmod(filepath.Join(from, "ro"), 0o555)); err != nil {
		t.Fatal(err)
	}
	if err := moveTree(from, to); err != nil {
		t.Fatal(err)
	}
	for name, want := range map[string]string{"mine": "own", "new": "saved", "dir/new": "saved", "dir/mine": "own", "ro/x": "saved"} {
		if b, _ := os.ReadFile(filepath.Join(to, name)); string(b) != want {
			t.Errorf("%s is %q, want %q", name, b, want)
		}
	}
	if fi, err := os.Stat(filepath.Join(to, "ro")); err != nil || fi.Mode().Perm() != 0o555 {
		t.Errorf("the read-only directory: %v (%v)", fi, err)
	}
	if got, _ := os.ReadDir(other); len(got) != 0 {
		t.Errorf("moved through a link: %v", got)
	}
	if err := errors.Join(removeTree(to), removeTree(from), removeTree(filepath.Join(work, "none"))); err != nil || exists(to) {
		t.Errorf("removing it: %v", err)
	}
}

// An archive has no more entries than it may, whoever makes it: packing stops there, and one that has more is not
// unpacked. A directory that the checkout has anyway is none.
func TestAnArchiveHasSoManyEntries(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	writeFiles(t, dir, map[string]string{"a/1": "x", "a/2": "x", "b": "x"})
	if err := os.Symlink("b", filepath.Join(dir, "l")); err != nil {
		t.Fatal(err)
	}
	unpack := func(from string, most int) error {
		t.Helper()
		f, err := os.Open(from)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = f.Close() }()
		return unpackTree(t.Context(), f, t.TempDir(), WorkDir+"/home", setupRoots(WorkDir, "app"), most)
	}
	all, err := packed(t, dir, func(p *packing) { p.entries = 5 }) // a, a/1, a/2, b, l
	if err != nil {
		t.Fatalf("as many as it may: %v", err)
	}
	if err := unpack(all, 5); err != nil {
		t.Errorf("unpacking as many as it may: %v", err)
	}
	if err := unpack(all, 4); !errors.Is(err, errBadArchive) {
		t.Errorf("unpacking one more: %v", err)
	}
	if to, err := packed(t, dir, func(p *packing) { p.entries = 4 }); !errors.Is(err, errSavedCopyTooBig) || exists(to) {
		t.Errorf("packing one more: %v, there %v", err, exists(to))
	}
	if _, err := packed(t, dir, func(p *packing) { p.entries, p.known = 4, func(n string) bool { return n == "a" } }); err != nil {
		t.Errorf("with a directory of the checkout's: %v", err)
	}
	if _, err := packed(t, filepath.Join(dir, "a"), func(p *packing) { p.entries = 1 }); !errors.Is(err, errSavedCopyTooBig) {
		t.Errorf("a directory with more names than that: %v", err)
	}
	// Few entries with long names take memory too.
	count := tally{}
	long := &tar.Header{Name: strings.Repeat("d/", 2<<10), Linkname: strings.Repeat("x", maxArchiveLink)}
	n := 0
	for ; count.add(long); n++ {
	}
	if want := maxArchiveNames / (8 << 10); n != want {
		t.Errorf("%d entries with 8 KiB of names, want %d", n, want)
	}
}
