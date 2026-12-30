package botguard

import (
	"strings"
	"testing"
)

// wrote is a command that writes body to /x/r.sh and then runs then.
func wrote(body, then string) string {
	return "cat > /x/r.sh <<'EOF'\n" + body + "\nEOF\n" + then
}

const byArm = `#!/bin/bash
set -euo pipefail
usage() { echo "usage: $0 check|restart"; exit 2; }
case "${1:-}" in
  check|status) docker ps ;;
  restart)
    docker restart example-app
    ;;
  -h|--help) usage ;;
  *) usage ;;
esac`

// What a script does depends on how it is run: a change counts when that run makes it.
func TestAScriptIsReadAsItIsRun(t *testing.T) {
	const plain = "docker restart example-app"
	byIf := "if [ \"$1\" = restart ]; then\n  docker restart example-app\nelif [ \"$1\" = check ]; then docker ps\nelse echo usage; fi"
	early := "if [ \"${1:-check}\" = check ]; then docker ps; exit 0; fi\ndocker restart example-app"
	for name, c := range map[string]struct {
		script string
		want   Kind
	}{
		// Only read for its grammar.
		"bash -n":                 {wrote(plain, "bash -n /x/r.sh && echo ok"), None},
		"sh -n":                   {wrote(plain, "sh -n /x/r.sh"), None},
		"zsh -n":                  {wrote(plain, "zsh -n /x/r.sh"), None},
		"bash -nv":                {wrote(plain, "bash -nv /x/r.sh"), None},
		"bash -un":                {wrote(plain, "bash -un /x/r.sh"), None},
		"sh -en":                  {wrote(plain, "sh -en /x/r.sh"), None},
		"-x -n":                   {wrote(plain, "bash -x -n /x/r.sh"), None},
		"-o noexec":               {wrote(plain, "bash -o noexec /x/r.sh"), None},
		"-eo noexec":              {wrote(plain, "bash -eo noexec /x/r.sh"), None},
		"-n from standard input":  {"bash -n <<'EOF'\n" + plain + "\nEOF", None},
		"-nc":                     {"bash -nc '" + plain + "'", None},
		"-n, then run":            {wrote(plain, "bash -n /x/r.sh && bash /x/r.sh"), Container},
		"run":                     {wrote(plain, "bash /x/r.sh"), Container},
		"run with other options":  {wrote(plain, "bash -x -e /x/r.sh"), Container},
		"-euo pipefail":           {wrote(plain, "bash -euo pipefail /x/r.sh"), Container},
		"+n":                      {wrote(plain, "bash +n /x/r.sh"), Container},
		"by zsh":                  {wrote(plain, "zsh /x/r.sh"), Container},
		"-n as the script's word": {wrote(plain, "bash /x/r.sh -n"), Container},
		"with an unused word":     {wrote(plain, "bash /x/r.sh check"), Container},
		"--help":                  {wrote(plain, "bash /x/r.sh --help"), None},
		"--help of one with arms": {wrote(byArm, "bash /x/r.sh --help"), None},

		// The arm that its arguments choose.
		"the arm that reads":       {wrote(byArm, "bash /x/r.sh check"), None},
		"another word of that arm": {wrote(byArm, "bash /x/r.sh status"), None},
		"the arm that changes":     {wrote(byArm, "bash /x/r.sh restart"), Container},
		"both, one after another":  {wrote(byArm, "bash -n /x/r.sh; bash /x/r.sh check; bash /x/r.sh restart"), Container},
		"no arm":                   {wrote(byArm, "bash /x/r.sh other"), None},
		"no word":                  {wrote(byArm, "bash /x/r.sh"), None},
		"a word nobody knows yet":  {wrote(byArm, "bash /x/r.sh \"$(cat mode)\""), None},
		"an arm behind a change":   {wrote("docker stop example-app\n"+byArm, "bash /x/r.sh check"), Container},
		"a change behind the arms": {wrote(byArm+"\ndocker stop example-app", "bash /x/r.sh check"), Container},
		"behind arms that end it":  {wrote(byArm+"\ndocker stop example-app", "bash /x/r.sh other"), None},
		"the default arm":          {wrote("case $1 in check) docker ps;; *) docker stop example-app;; esac", "bash /x/r.sh go"), Container},
		"a glob":                   {wrote("case $1 in re*) docker stop example-app;; esac", "bash /x/r.sh restart"), Container},
		"a glob that is another":   {wrote("case $1 in re*) docker stop example-app;; esac", "bash /x/r.sh check"), None},
		"an arm that falls on":     {wrote("case $1 in a) date;& b) docker stop example-app;; esac", "bash /x/r.sh a"), Container},
		"its own variable":         {wrote("mode=\"${1:-check}\"\ncase \"$mode\" in check) docker ps;; go) docker stop example-app;; esac", "bash /x/r.sh"), None},
		"its own variable, chosen": {wrote("mode=\"${1:-check}\"\ncase \"$mode\" in check) docker ps;; go) docker stop example-app;; esac", "bash /x/r.sh go"), Container},
		"after shift":              {wrote("shift\ncase $1 in go) docker stop example-app;; esac", "bash /x/r.sh x go"), Container},
		"arms in arms":             {wrote("case $1 in a) case $2 in x) docker ps;; y) docker stop example-app;; esac;; esac", "bash /x/r.sh a x"), None},
		"arms in arms, chosen":     {wrote("case $1 in a) case $2 in x) docker ps;; y) docker stop example-app;; esac;; esac", "bash /x/r.sh a y"), Container},
		"in a loop":                {wrote("while [ $# -gt 0 ]; do case $1 in --go) docker stop example-app;; esac; shift; done", "bash /x/r.sh --go"), Container},

		// A condition on them.
		"if, not chosen":       {wrote(byIf, "bash /x/r.sh check"), None},
		"if, neither":          {wrote(byIf, "bash /x/r.sh"), None},
		"if, chosen":           {wrote(byIf, "bash /x/r.sh restart"), Container},
		"it ends before":       {wrote(early, "bash /x/r.sh"), None},
		"it does not end":      {wrote(early, "bash /x/r.sh go"), Container},
		"&&, not chosen":       {wrote("[ \"$1\" = go ] && docker stop example-app", "bash /x/r.sh check"), None},
		"&&, chosen":           {wrote("[ \"$1\" = go ] && docker stop example-app", "bash /x/r.sh go"), Container},
		"||, not reached":      {wrote("[ $# -eq 1 ] || { docker stop example-app; date; }", "bash /x/r.sh check"), None},
		"||, reached":          {wrote("[ $# -eq 1 ] || { date; docker stop example-app; }", "bash /x/r.sh"), Container},
		"a wrong use ends it":  {wrote("[ $# -eq 1 ] || { echo usage; exit 2; }\ndocker stop example-app", "bash /x/r.sh"), None},
		"a right use goes on":  {wrote("[ $# -eq 1 ] || { echo usage; exit 2; }\ndocker stop example-app", "bash /x/r.sh x"), Container},
		"not":                  {wrote("if ! [ \"$1\" = check ]; then docker stop example-app; fi", "bash /x/r.sh check"), None},
		"not, chosen":          {wrote("if ! [ \"$1\" = check ]; then docker stop example-app; fi", "bash /x/r.sh go"), Container},
		"one we cannot reckon": {wrote("if [[ $1 =~ ^g ]]; then docker stop example-app; fi", "bash /x/r.sh check"), None},

		// Functions that they choose.
		"a function not called":       {wrote("go() { docker stop example-app; }\nlook() { docker ps; }\n\"$1\"", "bash /x/r.sh look"), None},
		"a function called":           {wrote("go() { docker stop example-app; }\nlook() { docker ps; }\n\"$1\"", "bash /x/r.sh go"), Container},
		"main \"$@\"":                 {wrote("main() { case $1 in check) docker ps;; go) docker stop example-app;; esac; }\nmain \"$@\"", "bash /x/r.sh check x"), None},
		"main \"$@\", chosen":         {wrote("main() { case $1 in check) docker ps;; go) docker stop example-app;; esac; }\nmain \"$@\"", "bash /x/r.sh go x"), Container},
		"a function's return":         {wrote("f() { [ \"$1\" = check ] && return; docker stop example-app; }\nf \"$1\"\ndocker ps", "bash /x/r.sh check"), None},
		"what follows the return":     {wrote("f() { return; }\nf\ndocker stop example-app", "bash /x/r.sh check"), Container},
		"bash -c with its words":      {"bash -c 'case $1 in check) docker ps;; go) docker stop example-app;; esac' _ check", None},
		"bash -c, chosen":             {"bash -c 'case $1 in check) docker ps;; go) docker stop example-app;; esac' _ go", Container},
		"over ssh, bash -s":           {"ssh example-host bash -s check <<'EOF'\n" + byArm + "\nEOF", None},
		"over ssh, bash -s, chosen":   {"ssh example-host bash -s restart <<'EOF'\n" + byArm + "\nEOF", Container},
		"a list of words, no command": {"CMD=(docker stop example-app)\necho \"${CMD[@]}\"", None},

		// A variable that the run itself sets, or may, decides nothing.
		"set when something fails":      {wrote("ok=1\ncurl -sf localhost || ok=0\n[ $ok = 1 ] && docker stop example-app", "bash /x/r.sh"), Container},
		"set under a condition":         {wrote("busy=0\nif pgrep x; then busy=1; fi\nif [ $busy = 0 ]; then docker stop example-app; fi", "bash /x/r.sh"), Container},
		"set in a loop":                 {wrote("up=no\nfor i in 1 2; do up=yes; done\n[ \"$up\" = no ] && docker stop example-app", "bash /x/r.sh"), Container},
		"read":                          {wrote("up=no\nread up\n[ \"$up\" = yes ] && docker stop example-app", "bash /x/r.sh"), Container},
		"set in a subshell":             {wrote("up=no\n(up=yes)\n[ \"$up\" = no ] && docker stop example-app", "bash /x/r.sh"), Container},
		"set in an arm nobody knows":    {wrote("up=no\ncase \"$(cat m)\" in y) up=yes;; esac\n[ \"$up\" = yes ] && docker stop example-app", "bash /x/r.sh"), Container},
		"typed, set when it fails":      {"ok=1; curl -sf localhost || ok=0; [ $ok = 1 ] && docker stop example-app", Container},
		"typed, exit when it is wrong":  {"n=1; [ $n = 1 ] || exit 1; docker stop example-app", Container},
		"a default for a missing word":  {wrote("mode=$1\n[ -n \"$mode\" ] || mode=check\n[ \"$mode\" = go ] && docker stop example-app", "bash /x/r.sh"), None},
		"a default that a word changes": {wrote("mode=check\n[ $# -gt 0 ] && mode=$1\nif [ \"$mode\" = go ]; then docker stop example-app; fi", "bash /x/r.sh go"), Container},
		"a default that stays":          {wrote("mode=check\n[ $# -gt 0 ] && mode=$1\nif [ \"$mode\" = go ]; then docker stop example-app; fi", "bash /x/r.sh"), None},
		"set --":                        {wrote("set -- go\ncase $1 in go) docker stop example-app;; esac", "bash /x/r.sh"), Container},

		// What only the run itself knows is a change that somebody means to make, as before.
		"a condition of the moment":            {wrote("if ! curl -sf localhost; then docker restart example-app; fi", "bash /x/r.sh"), Container},
		"a test of what it finds":              {"ssh example-host 'bash -s' <<'EOF'\nR=acme/app; S=abc\ntest \"$(git ls-remote https://example.com/$R | cut -f1)\" = $S && gh workflow run test.yml -R $R\nEOF", Workflow},
		"the same, of its own word":            {wrote("[ \"$(docker inspect -f x $1)\" = down ] && docker restart $1", "bash /x/r.sh example-app"), Container},
		"typed, on what it reads":              {"S=$(gh run view 900 -q .status); if [ \"$S\" = completed ]; then gh run rerun 900; fi", CIRetry},
		"typed, && on what it reads":           {"[ \"$(git rev-parse HEAD)\" = \"$C\" ] && gh workflow run test.yml", Workflow},
		"typed, exit elsewhere":                {"docker ps || exit 1; docker restart example-app", Container},
		"typed arms on what nobody knows":      {"case \"$(cat mode)\" in go) docker stop example-app;; esac", None},
		"a change of the condition":            {"if docker restart example-app; then date; fi", Container},
		"behind an if":                         {"if true; then date; fi; docker restart example-app", Container},
		"in a subshell, whose exit is its own": {wrote("(exit 0)\ndocker stop example-app", "bash /x/r.sh"), Container},
	} {
		if got := Check(c.script); got != c.want {
			t.Errorf("%s = %q, want %q", name, got, c.want)
		}
	}
}

// Reads that look like changes, each beside the change that it looks like.
func TestAReadIsNotTakenForTheChangeBesideIt(t *testing.T) {
	const ssh = "ssh example-host 'docker exec -i app-db psql' <<'SQL'\n"
	for _, c := range []struct {
		script string
		want   Kind
	}{
		{"ssh example-host 'docker exec example-app php artisan tinker --execute \"echo User::count();\"'", None},
		{"docker exec example-test-app php artisan tinker <<< 'echo 1;'", None},
		{"php artisan tinker", None},
		{"scripts/coolify-tinker php <<< 'echo 1;'", Production},
		{"ssh example-host scripts/coolify-tinker deploy abc", Production},
		{"scripts/coolify-tinker --dry-run deploy abc", None},

		{"gh api https://api.github.com/graphql -f query='query { viewer { login } }'", None},
		{"gh api /graphql -f query='{ viewer { login } }'", None},
		{"gh api https://github.example.com/api/graphql -f query='query { viewer { login } }'", None},
		{"gh api https://api.github.com/graphql -f query='mutation { addStar(input: {}) { clientMutationId } }'", GitHub},
		{"gh api /graphql -f query='mutation { addStar(input: {}) { clientMutationId } }'", GitHub},
		{"gh api https://github.example.com/api/graphql -f query='mutation($a: ID!) { addStar(input: {}) { clientMutationId } }'", GitHub},
		{"gh api https://api.github.com/search/issues -f q=x", None},
		{"gh api https://api.github.com/repos/acme/app/issues -f title=x", GitHub},
		{"gh api https://github.example.com/api/v3/repos/acme/app/issues -f title=x", GitHub},
		{"gh api -X POST https://api.github.com/repos/acme/app/actions/runs/9/rerun", CIRetry},

		{"gh issue develop --list 3", None},
		{"gh issue develop 3 -l", None},
		{"gh issue develop 3", GitHub},
		{"gh issue develop 3 --name list", GitHub},
		{"gh pr create --dry-run --title x --body y", None},
		{"gh pr create --title x --body y", GitHub},
		{"gh pr create --title --dry-run --body y", GitHub},
		{"gh repo sync", None},
		{"gh repo sync --branch main", None},
		{"gh repo sync -b main --force", None},
		{"gh repo sync acme/app", GitHub},
		{"gh repo sync acme/app --source acme/up -b main", GitHub},
		{"gh repo sync --branch main acme/app", GitHub},

		{ssh + `SELECT E'it\'s; UPDATE x set y=1'` + "\nSQL", None},
		{ssh + `SELECT e'it\'s; UPDATE x set y=1', E'a\\\'; DELETE FROM x'` + "\nSQL", None},
		{ssh + `SELECT E'escaped backslash\\'; UPDATE x set y=1` + "\nSQL", Database},
		{ssh + `SELECT E'it\'s'; UPDATE x set y=1` + "\nSQL", Database},
		{ssh + `SELECT E'it''s; UPDATE x set y=1'` + "\nSQL", None},
		{ssh + `SELECT 'it''s; UPDATE x set y=1'` + "\nSQL", None},
		{ssh + `SELECT 'it''s'; UPDATE x set y=1` + "\nSQL", Database},
		{ssh + `SELECT 'C:\'; UPDATE x set y=1` + "\nSQL", Database}, // a plain text takes no escapes
		{ssh + `SELECT 'the letter E'; UPDATE x set y='1'` + "\nSQL", Database},
	} {
		if got := Check(c.script); got != c.want {
			t.Errorf("%s = %q, want %q", strings.ReplaceAll(c.script, "\n", "⏎"), got, c.want)
		}
	}
}
