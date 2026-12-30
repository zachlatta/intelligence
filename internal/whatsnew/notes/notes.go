// Package notes reads and checks the release notes that internal/whatsnew builds into the binary.
// It holds no files itself, so internal/preflight, which every commit hook builds, can check them
// too without carrying the demos.
//
// A note is one file, entries/<id>.json, so two branches that each add one never conflict. The
// older notes are one list, entries.json, which still loads and still takes new ones.
package notes

import (
	"bytes"
	"cmp"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"path"
	"regexp"
	"slices"
	"strings"
	"time"
)

type Entry struct {
	ID       string `json:"id"`                 // a lowercase slug, never changed once released: seen state keys on it
	Released string `json:"released,omitempty"` // YYYY-MM-DD, or none: the list goes by when the server published it
	Title    string `json:"title"`
	Summary  string `json:"summary"`            // a few plain sentences: what it is and where to find it
	Media    string `json:"media,omitempty"`    // a file in media/: a GIF, image or short MP4 demo
	MediaAlt string `json:"mediaAlt,omitempty"` // what the demo shows, for those who cannot see it
}

const (
	ListFile = "entries.json" // the older notes, one list
	Dir      = "entries"      // the notes with a file each
	readme   = "README.md"    // the one other file Dir holds: Go embeds no empty folder

	maxSummary = 600 // bytes
)

var slug = regexp.MustCompile(`^[a-z0-9]+(-[a-z0-9]+)*$`)

// A FileError is what is wrong with one file of notes.
type FileError struct {
	File   string // relative to internal/whatsnew
	Reason string
}

func (e *FileError) Error() string { return e.File + ": " + e.Reason }

// Load reads every note in fsys, from ListFile and Dir together. The What's New page lists them by
// when the server first published each; among those it published at once, in the order given here:
//
//  1. those without a typed day (Released), then newest first by it;
//  2. on the same date, the notes with a file each before those in ListFile;
//  3. among notes with a file each, by id, A to Z; among those in ListFile, in the list's order.
//
// ListFile must itself be newest first, so its notes always keep their order among themselves. The
// error has a FileError for every problem found.
func Load(fsys fs.FS) ([]Entry, error) {
	b, err := fs.ReadFile(fsys, ListFile)
	if err != nil {
		return nil, err
	}
	list, problems := parseList(b)
	listed := map[string]bool{}
	for _, e := range list {
		listed[e.ID] = true
	}
	all, more, err := ReadDir(fsys, listed)
	if err != nil {
		return nil, err
	}
	if problems = append(problems, more...); len(problems) > 0 {
		errs := make([]error, len(problems))
		for i, p := range problems {
			errs[i] = p
		}
		return nil, errors.Join(errs...)
	}
	all = append(all, list...)
	// dates are YYYY-MM-DD, so they sort as text; the sort is stable, so equal dates stay as they are
	slices.SortStableFunc(all, func(a, b Entry) int {
		if a.Released == "" || b.Released == "" {
			return cmp.Compare(len(a.Released), len(b.Released))
		}
		return strings.Compare(b.Released, a.Released)
	})
	return all, nil
}

// ReadDir reads the notes with a file each, by id, and says what is wrong with each file that is
// not a good note. listed holds the ids in ListFile, which no file may repeat. A missing Dir has no
// notes.
func ReadDir(fsys fs.FS, listed map[string]bool) ([]Entry, []*FileError, error) {
	files, err := fs.ReadDir(fsys, Dir)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil, nil
	}
	if err != nil {
		return nil, nil, err
	}
	var good []Entry
	var problems []*FileError
	from := map[string]string{} // each id's file
	for _, f := range files {
		name, file := f.Name(), path.Join(Dir, f.Name())
		bad := func(format string, args ...any) {
			problems = append(problems, &FileError{File: file, Reason: fmt.Sprintf(format, args...)})
		}
		if name == readme || strings.HasPrefix(name, ".") && path.Ext(name) != ".json" {
			continue // a hidden file (an editor's, the system's) is no note
		}
		if !f.Type().IsRegular() || path.Ext(name) != ".json" {
			bad("only release notes (<id>.json) and %s belong in %s/", readme, Dir)
			continue
		}
		b, err := fs.ReadFile(fsys, file)
		if err != nil {
			return nil, nil, err
		}
		var e Entry
		if err := decode(b, &e); err != nil {
			bad("not a release note: %v", err)
			continue
		}
		before := len(problems)
		if name != e.ID+".json" {
			bad("the file is not named after its id %q: want %s.json", e.ID, e.ID)
		}
		if other := from[e.ID]; other != "" {
			bad("id %q is also in %s", e.ID, other)
		} else {
			from[e.ID] = file
		}
		if listed[e.ID] {
			bad("id %q is also in %s", e.ID, ListFile)
		}
		for _, reason := range check(e) {
			bad("%s", reason)
		}
		if len(problems) == before {
			good = append(good, e)
		}
	}
	slices.SortFunc(good, func(a, b Entry) int { return strings.Compare(a.ID, b.ID) })
	return good, problems, nil
}

func parseList(b []byte) ([]Entry, []*FileError) {
	var list []Entry
	if err := decode(b, &list); err != nil {
		return nil, []*FileError{{File: ListFile, Reason: err.Error()}}
	}
	var problems []*FileError
	seen := map[string]bool{}
	for i, e := range list {
		bad := func(reason string) {
			problems = append(problems, &FileError{File: ListFile, Reason: fmt.Sprintf("entry %d (%q): %s", i+1, e.ID, reason)})
		}
		if seen[e.ID] {
			bad("its id repeats an earlier entry's")
		}
		seen[e.ID] = true
		for _, reason := range check(e) {
			bad(reason)
		}
		if e.Released == "" {
			bad("it needs a released date (YYYY-MM-DD)")
		}
		if i > 0 && e.Released > list[i-1].Released {
			bad("entries go newest first, but it is newer than the one before it")
		}
	}
	return list, problems
}

// decode reads b as exactly one JSON value with only v's fields.
func decode(b []byte, v any) error {
	dec := json.NewDecoder(bytes.NewReader(b))
	dec.DisallowUnknownFields()
	if err := dec.Decode(v); err != nil {
		if errors.Is(err, io.EOF) {
			return errors.New("the file is empty")
		}
		return err
	}
	if _, err := dec.Token(); !errors.Is(err, io.EOF) {
		return errors.New("there is more text after the JSON")
	}
	return nil
}

// check says what is wrong with an entry by itself. Its demo's file is checked where the demos are:
// internal/whatsnew's tests and internal/preflight.
func check(e Entry) []string {
	var bad []string
	if !slug.MatchString(e.ID) {
		bad = append(bad, fmt.Sprintf("id %q is not a lowercase slug", e.ID))
	}
	if _, err := time.Parse(time.DateOnly, e.Released); err != nil && e.Released != "" {
		bad = append(bad, fmt.Sprintf("released %q is not a date (YYYY-MM-DD)", e.Released))
	}
	if strings.TrimSpace(e.Title) == "" {
		bad = append(bad, "it needs a title")
	}
	if strings.TrimSpace(e.Summary) == "" {
		bad = append(bad, "it needs a summary")
	}
	if len(e.Summary) > maxSummary {
		bad = append(bad, fmt.Sprintf("its summary is %d bytes; keep it short (%d at most)", len(e.Summary), maxSummary))
	}
	if e.Media != "" && strings.TrimSpace(e.MediaAlt) == "" {
		bad = append(bad, "its media needs alt text (mediaAlt)")
	}
	return bad
}
