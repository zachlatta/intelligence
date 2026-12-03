package devbox

import (
	"errors"
	"fmt"
	"path"
	"slices"
	"strings"

	"github.com/zachlatta/intelligence/internal/hostclient"
)

// ErrInvalidRepo is returned when a requested repository spec or directory is malformed.
var ErrInvalidRepo = errors.New("invalid repository specification")

// RepoSpec names a repository to clone and register on a burst devbox.
// Repo is the GitHub slug ("owner/name") or HTTPS URL; Directory is the target path on the box
// (optional: defaults to "~/dev/<owner>/<name>").
type RepoSpec struct {
	Repo      string `json:"repo"`
	Directory string `json:"directory,omitempty"`
}

// NormalizeRepoSpec validates and normalizes a RepoSpec. If Repo is omitted and Directory ends
// with "/<owner>/<name>", Repo is inferred from those two path segments.
func NormalizeRepoSpec(in RepoSpec) (RepoSpec, error) {
	repo := strings.TrimSpace(in.Repo)
	dir := strings.TrimSpace(in.Directory)
	if dir != "" {
		if strings.ContainsAny(dir, "\r\n\x00") || slices.Contains(strings.Split(dir, "/"), "..") {
			return RepoSpec{}, fmt.Errorf("%w: directory %q is not a clean path", ErrInvalidRepo, dir)
		}
		if !strings.HasPrefix(dir, "/") && !strings.HasPrefix(dir, "~/") {
			return RepoSpec{}, fmt.Errorf("%w: directory %q must be absolute or start with ~/", ErrInvalidRepo, dir)
		}
		if strings.HasPrefix(dir, "/") {
			dir = path.Clean(dir)
		} else {
			dir = "~/" + strings.TrimPrefix(path.Clean(strings.TrimPrefix(dir, "~/")), "/")
		}
	}
	if repo == "" && dir != "" {
		repo = inferSlugFromDirectory(dir)
	}
	if repo == "" {
		return RepoSpec{}, fmt.Errorf("%w: repository slug (owner/name) or directory is required", ErrInvalidRepo)
	}
	slug, _, err := hostclient.ValidateDevboxRepo(repo, false)
	if err != nil {
		return RepoSpec{}, fmt.Errorf("%w: %v", ErrInvalidRepo, err)
	}
	return RepoSpec{Repo: slug, Directory: dir}, nil
}

// ParseRepoSpecString parses CLI/UI shorthand:
//   - "owner/name"
//   - "/abs/path/to/owner/name" (infers owner/name from last two segments)
//   - "owner/name:/abs/or/tilde/dir" (explicit GitHub slug + target checkout directory)
//   - "https://github.com/owner/name:/abs/or/tilde/dir"
func ParseRepoSpecString(raw string) (RepoSpec, error) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return RepoSpec{}, fmt.Errorf("%w: empty repository", ErrInvalidRepo)
	}
	if strings.HasPrefix(s, "https://") || strings.HasPrefix(s, "http://") || strings.HasPrefix(s, "ssh://") {
		schemeIdx := strings.Index(s, "://")
		rest := s[schemeIdx+3:]
		if slash := strings.Index(rest, "/"); slash > 0 {
			afterHost := rest[slash:]
			if idx := strings.Index(afterHost, ":/"); idx >= 0 {
				split := schemeIdx + 3 + slash + idx
				return NormalizeRepoSpec(RepoSpec{Repo: s[:split], Directory: s[split+1:]})
			}
			if idx := strings.Index(afterHost, ":~/"); idx >= 0 {
				split := schemeIdx + 3 + slash + idx
				return NormalizeRepoSpec(RepoSpec{Repo: s[:split], Directory: s[split+1:]})
			}
		}
		return NormalizeRepoSpec(RepoSpec{Repo: s})
	}
	if strings.HasPrefix(s, "git@") {
		if firstColon := strings.Index(s, ":"); firstColon > 0 {
			afterHost := s[firstColon+1:]
			if idx := strings.Index(afterHost, ":/"); idx >= 0 {
				split := firstColon + 1 + idx
				return NormalizeRepoSpec(RepoSpec{Repo: s[:split], Directory: s[split+1:]})
			}
			if idx := strings.Index(afterHost, ":~/"); idx >= 0 {
				split := firstColon + 1 + idx
				return NormalizeRepoSpec(RepoSpec{Repo: s[:split], Directory: s[split+1:]})
			}
		}
		return NormalizeRepoSpec(RepoSpec{Repo: s})
	}
	if repoPart, dirPart, ok := strings.Cut(s, ":"); ok {
		return NormalizeRepoSpec(RepoSpec{Repo: repoPart, Directory: dirPart})
	}
	if strings.HasPrefix(s, "/") || strings.HasPrefix(s, "~/") {
		return NormalizeRepoSpec(RepoSpec{Directory: s})
	}
	return NormalizeRepoSpec(RepoSpec{Repo: s})
}

// NormalizeRepoSpecs validates and deduplicates a list of RepoSpecs (by directory if set, else
// by lowercased repo slug).
func NormalizeRepoSpecs(list []RepoSpec) ([]RepoSpec, error) {
	if len(list) == 0 {
		return []RepoSpec{}, nil
	}
	out := make([]RepoSpec, 0, len(list))
	seen := map[string]bool{}
	for _, item := range list {
		norm, err := NormalizeRepoSpec(item)
		if err != nil {
			return nil, err
		}
		key := strings.ToLower(norm.Directory)
		if key == "" {
			key = "repo:" + strings.ToLower(norm.Repo)
		}
		if seen[key] {
			continue
		}
		seen[key] = true
		out = append(out, norm)
	}
	return out, nil
}

func inferSlugFromDirectory(dir string) string {
	clean := strings.TrimSuffix(strings.TrimPrefix(dir, "~/"), "/")
	parts := strings.Split(clean, "/")
	var nonEmpty []string
	for _, p := range parts {
		if p != "" {
			nonEmpty = append(nonEmpty, p)
		}
	}
	if len(nonEmpty) < 2 {
		return ""
	}
	owner := nonEmpty[len(nonEmpty)-2]
	name := nonEmpty[len(nonEmpty)-1]
	if owner == "dev" || owner == "home" || owner == "Users" {
		return ""
	}
	return owner + "/" + name
}

// repoMatchesReported reports whether reportedDir (from host_repositories) satisfies spec.
func repoMatchesReported(spec RepoSpec, reportedDir string) bool {
	rep := path.Clean(strings.TrimSpace(reportedDir))
	if rep == "" || rep == "." {
		return false
	}
	if spec.Directory != "" {
		want := spec.Directory
		if strings.HasPrefix(want, "~/") {
			suffix := "/" + strings.TrimPrefix(want, "~/")
			return strings.HasSuffix(rep, suffix)
		}
		return rep == path.Clean(want)
	}
	if spec.Repo != "" {
		return strings.HasSuffix(rep, "/"+spec.Repo)
	}
	return false
}

// ParseAuthorizedKeys parses newline-separated (or literal "\n"-separated) OpenSSH public keys,
// ignoring blank lines and "#" comments, and returns canonical key lines.
func ParseAuthorizedKeys(raw string) ([]string, error) {
	raw = strings.ReplaceAll(raw, `\n`, "\n")
	var out []string
	for _, line := range strings.Split(raw, "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		norm, _, err := hostclient.NormalizeSSHPublicKey(line)
		if err != nil {
			return nil, fmt.Errorf("authorized key: %w", err)
		}
		if !slices.Contains(out, norm) {
			out = append(out, norm)
		}
	}
	slices.Sort(out)
	return out, nil
}
