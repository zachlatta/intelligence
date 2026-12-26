package workflow

import (
	"context"
	"fmt"
	"slices"
	"strings"

	"github.com/jackc/pgx/v5"

	"github.com/zachlatta/intelligence/internal/hostclient"
)

// Two hosts often keep one project in different folders (/srv/dev/example/app and
// /opt/dev/example/app). A project is therefore the GitHub repository its origin names, however the
// remote is written, and a run on another host works in that host's own folder for it. This file is
// the one place that decides which folder that is; every path that places, moves, starts or retries
// a run asks it.

// repoRef is a directory as host names it. A host that does not report the directory (or "") stands
// for whichever of the account's hosts do, when they agree on what it is.
type repoRef struct{ host, dir string }

// repoFolder is a directory a host reports: the GitHub repository its origin names ("" when it has no
// origin, or one elsewhere), and whether it is aside: not the host's folder for that repository, but a
// worktree of it or a folder inside a checkout. Paseo lists any folder an agent worked in as a git
// project, and git gives one inside a run's worktree the worktree's origin; it is no second copy.
type repoFolder struct {
	repository string
	aside      bool
}

// repoPlaces is the directories an account's hosts report: host, then directory.
type repoPlaces map[string]map[string]repoFolder

// loadRepoPlaces reads them. A folder is aside when git on its host said it is not the top of its own
// clone (hosts.projects[].checkout), or, of a host whose client is too old to say or whose git did not
// answer, when it is, or is inside, the directory of one of the host's worktree workspaces. Its origin
// is kept either way: it is what keeps another repository's run out of it (on).
func loadRepoPlaces(ctx context.Context, q repoQuerier, account int64) (repoPlaces, error) {
	rows, err := q.Query(ctx, `WITH folders AS (
			SELECT hr.host, hr.directory, github_repository(max(hr.origin_url)) AS repository
			FROM host_repositories hr JOIN host_keys k ON k.host = hr.host
			WHERE k.account_id = $1 GROUP BY hr.host, hr.directory
		), said AS (
			SELECT h.name AS host, p ->> 'directory' AS directory, max(p ->> 'checkout') AS checkout
			FROM hosts h CROSS JOIN LATERAL jsonb_array_elements(h.projects) p
			WHERE coalesce(p ->> 'checkout', '') <> '' GROUP BY 1, 2
		)
		SELECT f.host, f.directory, f.repository,
			CASE WHEN s.checkout IS NOT NULL THEN s.checkout <> $2
			ELSE f.repository <> '' AND EXISTS (SELECT 1 FROM workspaces w WHERE w.host = f.host AND w.kind = 'worktree' AND w.directory <> ''
				AND (f.directory = w.directory OR starts_with(f.directory, w.directory || '/'))) END
		FROM folders f LEFT JOIN said s ON s.host = f.host AND s.directory = f.directory`, account, hostclient.CheckoutOwn)
	if err != nil {
		return nil, err
	}
	p := repoPlaces{}
	var host, dir string
	var folder repoFolder
	_, err = pgx.ForEachRow(rows, []any{&host, &dir, &folder.repository, &folder.aside}, func() error {
		if p[host] == nil {
			p[host] = map[string]repoFolder{}
		}
		p[host][dir] = folder
		return nil
	})
	return p, err
}

// folders are host's own folders for repository, by name: its clones, not those aside.
func (p repoPlaces) folders(host, repository string) (dirs []string) {
	for dir, f := range p[host] {
		if f.repository == repository && !f.aside {
			dirs = append(dirs, dir)
		}
	}
	slices.Sort(dirs)
	return dirs
}

// sources are the hosts that say what ref is, by name: its own, or when that does not report the
// directory, every host that does.
func (p repoPlaces) sources(ref repoRef) (hosts []string) {
	if _, ok := p[ref.host][ref.dir]; ok {
		return []string{ref.host}
	}
	for host, dirs := range p {
		if _, ok := dirs[ref.dir]; ok {
			hosts = append(hosts, host)
		}
	}
	slices.Sort(hosts)
	return hosts
}

// identity is the GitHub repository ref is, and whether it is the one folder of it on each host that
// says so. It is "" when no origin is known, or when hosts that report the directory disagree.
func (p repoPlaces) identity(ref repoRef) (repository string, single bool) {
	single = true
	for i, host := range p.sources(ref) {
		r := p[host][ref.dir].repository
		if r == "" || i > 0 && r != repository {
			return "", false
		}
		repository = r
		single = single && slices.Equal(p.folders(host, r), []string{ref.dir})
	}
	return repository, single
}

// on is host's own directory for the project ref names, and whether host has it: the one folder of
// the same GitHub repository there. It never guesses: with no known origin, two folders of the
// repository on either host, or a ref that is itself aside, only the exact path counts, and never
// when the folder there is aside or its origin is another repository's.
func (p repoPlaces) on(host string, ref repoRef) (string, bool) {
	there, reported := p[host][ref.dir]
	if reported && host == ref.host {
		return ref.dir, true
	}
	repository, single := p.identity(ref)
	if repository != "" && single {
		if dirs := p.folders(host, repository); len(dirs) == 1 {
			return dirs[0], true
		}
	}
	return ref.dir, reported && !there.aside && (repository == "" || there.repository == "" || there.repository == repository)
}

// unclear says why host, which has clones of every one of refs, still cannot take them: which of
// several folders is the project is not clear on one side or the other, and on does not guess. It
// names those folders. It is "" for a host that can take them, or that lacks one.
func (p repoPlaces) unclear(host string, refs []repoRef) string {
	var why []string
	add := func(s string) {
		if !slices.Contains(why, s) {
			why = append(why, s)
		}
	}
	for _, ref := range refs {
		if _, ok := p.on(host, ref); ok {
			continue
		}
		repository, _ := p.identity(ref)
		there := p.folders(host, repository)
		if repository == "" || len(there) == 0 {
			return ""
		}
		several := func(host string, dirs []string) {
			if len(dirs) > 1 {
				add(fmt.Sprintf("%s is in %d folders on %s (%s)", repository, len(dirs), host, strings.Join(dirs, ", ")))
			}
		}
		for _, source := range p.sources(ref) {
			if p[source][ref.dir].aside {
				add(fmt.Sprintf("%s on %s is a worktree or a folder inside a checkout of %s, not a clone of its own", ref.dir, source, repository))
				continue
			}
			several(source, p.folders(source, repository))
		}
		several(host, there)
	}
	if len(why) == 0 {
		return ""
	}
	return host + " cannot take it: which folder is its project is unclear, as " + strings.Join(why, " and ")
}

// lacks says why host has no folder of its own for one of refs, naming the folders in question where
// it has some, or "" when it has every one.
func (p repoPlaces) lacks(host string, refs []repoRef) string {
	if p.has(host, refs) {
		return ""
	}
	if why := p.unclear(host, refs); why != "" {
		return why
	}
	for _, ref := range refs {
		if _, ok := p.on(host, ref); ok {
			continue
		}
		repository, _ := p.identity(ref)
		if repository == "" {
			return fmt.Sprintf("%s does not report %s", host, ref.dir)
		}
		var aside []string
		for dir, f := range p[host] {
			if f.repository == repository && f.aside {
				aside = append(aside, dir)
			}
		}
		if slices.Sort(aside); len(aside) > 0 {
			return fmt.Sprintf("%s has %s only as a worktree or a folder inside a checkout (%s), not a clone of its own", host, repository, strings.Join(aside, ", "))
		}
		return fmt.Sprintf("%s has no clone of %s", host, repository)
	}
	return ""
}

// named is on for a directory someone named for a run on host: host's own directory by that name
// first, else the project home (the workflow's host) knows by it.
func (p repoPlaces) named(host, home, dir string) (string, bool) {
	if _, ok := p[host][dir]; ok {
		return dir, true
	}
	return p.on(host, repoRef{home, dir})
}

// has says whether host has every one of refs.
func (p repoPlaces) has(host string, refs []repoRef) bool {
	for _, ref := range refs {
		if _, ok := p.on(host, ref); !ok {
			return false
		}
	}
	return true
}

// hasAllOf says whether host has a clone of every repository home reports, whatever folder it is in
// (without a known origin, the same path).
func (p repoPlaces) hasAllOf(host, home string) bool {
	for dir, f := range p[home] {
		if f.aside || f.repository != "" && len(p.folders(host, f.repository)) > 0 {
			continue
		}
		if _, ok := p.on(host, repoRef{home, dir}); !ok {
			return false
		}
	}
	return true
}

// repoOn is repoPlaces.on for one directory: host's own for the project ref names, and whether it
// has it.
func repoOn(ctx context.Context, q repoQuerier, account int64, host string, ref repoRef) (string, bool, error) {
	p, err := loadRepoPlaces(ctx, q, account)
	if err != nil {
		return "", false, err
	}
	dir, ok := p.on(host, ref)
	return dir, ok, nil
}

func namedRepoOn(ctx context.Context, q repoQuerier, account int64, host, home, dir string) (string, bool, error) {
	p, err := loadRepoPlaces(ctx, q, account)
	if err != nil {
		return "", false, err
	}
	local, ok := p.named(host, home, dir)
	return local, ok, nil
}

// repoDirs are refs' directories, as their own hosts name them.
func repoDirs(refs []repoRef) []string {
	dirs := make([]string, len(refs))
	for i, ref := range refs {
		dirs[i] = ref.dir
	}
	return dirs
}
