package workflow

import (
	"context"

	"github.com/jackc/pgx/v5"
)

// Two hosts often keep one project in different folders (/srv/dev/example/app and
// /opt/dev/example/app). A project is therefore the GitHub repository its origin names, however the
// remote is written, and a run on another host works in that host's own folder for it. This file is
// the one place that decides which folder that is; every path that places, moves, starts or retries
// a run asks it.

// repoRef is a directory as host names it. A host that does not report the directory (or "") stands
// for whichever of the account's hosts do, when they agree on what it is.
type repoRef struct{ host, dir string }

// repoPlaces is the repositories an account's hosts report: host, then directory, then the GitHub
// repository its origin names ("" when it has no origin, or one elsewhere).
type repoPlaces map[string]map[string]string

func loadRepoPlaces(ctx context.Context, q repoQuerier, account int64) (repoPlaces, error) {
	rows, err := q.Query(ctx, `SELECT hr.host, hr.directory, github_repository(max(hr.origin_url))
		FROM host_repositories hr JOIN host_keys k ON k.host = hr.host
		WHERE k.account_id = $1 GROUP BY hr.host, hr.directory`, account)
	if err != nil {
		return nil, err
	}
	p := repoPlaces{}
	var host, dir, repository string
	_, err = pgx.ForEachRow(rows, []any{&host, &dir, &repository}, func() error {
		if p[host] == nil {
			p[host] = map[string]string{}
		}
		p[host][dir] = repository
		return nil
	})
	return p, err
}

func (p repoPlaces) folders(host, repository string) (dirs []string) {
	for dir, r := range p[host] {
		if r == repository {
			dirs = append(dirs, dir)
		}
	}
	return dirs
}

// identity is the GitHub repository ref is, and whether each host that says so keeps it in one
// folder only. It is "" when no origin is known, or when hosts that report the directory disagree.
func (p repoPlaces) identity(ref repoRef) (repository string, single bool) {
	sources := []string{ref.host}
	if _, ok := p[ref.host][ref.dir]; !ok {
		sources = nil
		for host, dirs := range p {
			if _, ok := dirs[ref.dir]; ok {
				sources = append(sources, host)
			}
		}
	}
	single = true
	for i, host := range sources {
		r := p[host][ref.dir]
		if r == "" || i > 0 && r != repository {
			return "", false
		}
		repository = r
		single = single && len(p.folders(host, r)) == 1
	}
	return repository, single
}

// on is host's own directory for the project ref names, and whether host has it: the one folder of
// the same GitHub repository there. It never guesses: with no known origin, or two folders of the
// repository on either host, only the exact path counts, and never when its origin is another
// repository's.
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
	return ref.dir, reported && (repository == "" || there == "" || there == repository)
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
