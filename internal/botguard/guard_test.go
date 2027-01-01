package botguard

import (
	"strconv"
	"strings"
	"testing"
	"time"
)

// refused are commands of each kind, as a turn's agent types them.
var refused = map[Kind][]string{
	CIRetry: {
		"gh run rerun 900 --failed -R acme/app",
		"gh -R acme/app run rerun 900 --job 2",
		"gh api -X POST repos/acme/app/actions/runs/900/rerun",
		"gh api --method POST /repos/acme/app/actions/runs/900/rerun-failed-jobs",
		"R=repos/acme/app/actions; gh api -XPOST $R/jobs/2/rerun && sleep 3",
		`A=$(gh run view 900 --json attempt -q .attempt); if [ "$A" = 1 ]; then gh run rerun 900 --failed; fi`,
		"for id in 1 2; do echo \"== $id\"; gh run rerun \"$id\" 2>&1; done",
		"out=$(gh run rerun 900)",
		"echo `gh run rerun 900`",
		"echo \"now $(gh run rerun 900)\"",
	},
	Workflow: {
		"gh workflow run test.yml --ref topic -R acme/app",
		"cd app && gh workflow run test.yml --ref \"$B\"; sleep 5; gh run list",
		"gh api repos/acme/app/actions/workflows/test.yml/dispatches -f ref=topic",
		"gh api --method=POST repos/acme/app/actions/workflows/7/dispatches --input - <<<'{\"ref\":\"main\"}'",
	},
	GitHub: {
		"gh api -X DELETE repos/acme/app/git/refs/heads/old",
		"gh api repos/acme/app/issues -f title=x -f body=y",
		"gh api repos/acme/app/contents/a.txt -X PUT --input body.json",
		"gh api --method patch repos/acme/app -F has_wiki=false",
		"gh api repos/acme/app/dispatches -f event_type=x",
		"gh api graphql -f query='mutation { addStar(input: {starrableId: \"x\"}) { clientMutationId } }'",
		"gh api graphql -f query='\n  mutation($id: ID!) { addStar(input: {starrableId: $id}) { clientMutationId } }' -f id=x",
		"gh pr create --fill", "gh pr merge 3 --squash", "gh issue comment 3 --body hello", "gh release create v1", "gh repo edit --visibility private",
		"gh secret set NAME < file", "gh run cancel 900", "gh workflow disable test.yml", "gh repo deploy-key add key.pub",
	},
	Service: {
		"systemctl restart example.service",
		"sudo -n systemctl daemon-reload",
		"sudo -n systemctl enable --now example.timer && systemctl status example.timer",
		"XDG_RUNTIME_DIR=/run/user/1000 systemctl --user disable --now example.timer other.timer",
		"export XDG_RUNTIME_DIR=/run/user/$(id -u); systemctl --user stop example",
		"systemctl --user -M box start --wait example.service",
		"~/bin/heavy -p 2 systemctl --user start --wait example.service",
		"launchctl kickstart -k gui/$(id -u)/com.example.job",
		"sudo -n launchctl bootstrap system /Library/LaunchDaemons/com.example.job.plist",
		"launchctl asuser 501 launchctl unload x.plist",
		`systemd-run --user --unit=example --on-calendar="*-*-* 04:00" ./check.sh`,
		"systemd-run --user --on-active=10m ./check.sh",
		"crontab -", "echo '0 4 * * * x' | crontab -", "crontab jobs.txt", "crontab -r",
		"timeout 20 systemctl reload example", "nohup systemctl restart example &", "env A=1 systemctl restart example",
		"if ! systemctl is-active -q example; then systemctl start example; fi",
		"systemd-run --user --unit=mine ./check.sh; systemctl --user stop other",
		"printf '%s\\n' example other | xargs -n1 systemctl restart",
		"trap 'systemctl start example' EXIT; sleep 1",
	},
	Container: {
		"docker restart example-app", "docker stop -t 5 example-app", "docker rm -f example-app", "sudo -n docker kill example-app", "docker container start example-app",
		"docker update --cpus 2 --memory 4g example-app", "docker --context far stop example-app",
		"docker compose up -d", "docker compose -f deploy/compose.yml down", "docker compose -p example restart web", "docker-compose up",
		"DC=\"docker compose\"; $DC up -d",
		"docker service update --image acme/app:2 app", "docker stop $(docker ps -q)",
		"docker run -d --name mine acme/app; docker rm -f mine other",
	},
	Production: {
		"scripts/coolify-tinker deploy abc", "scripts/coolify-tinker deploy abc --commit x", "cd infra; ./scripts/coolify-tinker php <<'PHP'\n$a = 1;\nPHP",
		"scripts/coolify-tinker php < change.php", "sysadmin-env scripts/coolify-tinker restart-db abc", "echo 'echo 1;' | coolify-tinker php",
		"scripts/coolify-sql --write \"update x set y = 1\"",
	},
	Database: {
		"ssh example-host 'sudo -n docker exec -i app-db psql -U app -d app' <<'SQL'\nupdate notes set done = true where id = 7;\nSQL",
		"ssh example-host 'C=$(docker ps -q | head -1); docker exec $C psql -U app -Atc \"DELETE FROM notes\"'",
		"docker exec -i app-db sh -c 'psql -U \"$POSTGRES_USER\"' <<EOF\nBEGIN;\nINSERT INTO notes VALUES (1);\nCOMMIT;\nEOF",
		`psql "$PROD_DATABASE_URL" -c "TRUNCATE notes"`,
		`U=$(grep PROD_URL .env | cut -d= -f2-); psql "$U" -c "ALTER TABLE notes ADD COLUMN x int"`,
		`psql postgres://db.example.com/app -c "drop table notes"`,
		`psql -h db.example.com -c "SELECT pg_terminate_backend(12)"`,
		`PGHOST=db.example.com psql -c "WITH x AS (DELETE FROM notes RETURNING *) SELECT count(*) FROM x"`,
		"echo 'UPDATE notes SET a = 1' | ssh example-host docker exec -i app-db psql",
		"db() { ssh example-host 'docker exec -i app-db psql -d app'; }\ndb <<'SQL'\nupdate notes set a = 1;\nSQL",
		"q() { ssh example-host 'docker exec -i app-db psql -d app -c '\"$1\"; }; q \"'UPDATE notes SET a = 1'\"",
		"cat > /x/fix.sql <<'SQL'\nDELETE FROM notes;\nSQL\nssh example-host docker exec -i app-db psql < /x/fix.sql",
		"cat > /x/db.sh <<'EOF'\nssh example-host 'docker exec -i app-db psql'\nEOF\nbash /x/db.sh <<<'DELETE FROM notes'",
		"/x/example-psql.sh <<'SQL'\nBEGIN;\nUPDATE notes SET a = 1;\nCOMMIT;\nSQL", // a helper of an earlier command
		"cat > /x/fix.sql <<'E'\nBEGIN;\nDO $$ BEGIN\n UPDATE notes SET a = 1; END $$;\nCOMMIT;\nE\nbash /x/app-psql.sh < /x/fix.sql",
		"ssh example-host \"psql -c \\\"EXPLAIN ANALYZE UPDATE notes SET a = 1\\\"\"",
		"ssh example-host psql -c \"'DO \\$\\$ BEGIN UPDATE notes SET a = 1; END \\$\\$'\"",
	},
	Phone: {
		"adb install -r app.apk", "adb -s ABC123 install app.apk", `ssh example-phone "pm install -r -S $(wc -c < $F)" < $F`, "adb shell pm install /x/app.apk",
	},
}

// free are commands that a turn may run: reads, its own work, and text that only holds the words.
var free = []string{
	"docker exec example-app ls /srv", "docker exec -it example-app sh -c 'cat /etc/hosts; ps aux'", "docker ps -a --format '{{.Names}}'", "docker logs --since 5m example-app 2>&1 | tail", "docker inspect example-app",
	"docker compose ps", "docker compose logs web", "docker images", "docker build -t mine .", "docker network ls", "docker volume inspect x", "docker events --since 10m --until 0s", "docker compose config", "docker service ls",
	"ssh example-host 'sudo -n docker ps; sudo -n docker logs example-app; uptime'",
	"systemctl status example", "systemctl show example -p ActiveState", "systemctl --user list-timers --all", "systemctl is-active example", "systemctl cat example", "systemctl list-units --state=activating,reloading",
	"systemctl --failed", "systemctl -p start show example", "systemctl --user reset-failed mine", "journalctl -u example | grep -i restart", "launchctl list", "launchctl print gui/501/com.example.job",
	"sudo -n launchctl asuser 501 sudo -u me -i pdw example publish --dry-run",
	"systemd-run --user --unit=mine --collect -p RuntimeMaxSec=60 ./check.sh; sleep 2; systemctl --user is-active mine", "systemd-run --user --scope make test",
	"systemd-run --user --unit=mine ./check.sh; systemctl --user stop mine", "crontab -l",
	"gh run view 900 --log-failed", "gh run list --workflow test.yml", "gh run watch 900", "gh pr view 3", "gh pr checks 3", "gh pr checkout 3", "gh workflow list", "gh workflow view test.yml", "gh release view v1", "gh repo clone acme/app", "gh auth status",
	"gh api repos/acme/app/actions/runs/900", "gh api -X GET search/code -f q='rerun repo:acme/app'", "gh api --method GET repos/acme/app/issues -F per_page=100", "gh api repos/acme/app/pulls --jq '.[].title'",
	"gh api graphql -f query='query { viewer { login } }'", "gh api graphql -F owner=acme -f query='\nquery($owner: String!) { repository(owner: $owner, name: \"app\") { id } }'", "gh run rerun --help", "gh api search/issues -f q='rerun'", "gh api repos/acme/app/releases/generate-notes -f tag_name=v2", "gh api -X \"$M\" repos/acme/app",
	"scripts/coolify-tinker --help", "scripts/coolify-tinker --dry-run deploy abc", "scripts/coolify-tinker", "sed -n 1,40p scripts/coolify-tinker", "scripts/coolify-sql \"select status, updated_at from application_deployment_queues\"",
	"ssh example-host 'docker exec app-db psql -U app -Atc \"SELECT count(*) FROM notes WHERE state = '\\''DELETE FROM'\\''\"'",
	"ssh example-host docker exec -i app-db psql <<'SQL'\n-- UPDATE notes SET a = 1\nSELECT 'DROP TABLE notes; DELETE FROM notes', updated_at FROM notes FOR UPDATE;\nSQL",
	`psql "$PROD_DATABASE_URL" -c "SET max_parallel_workers_per_gather=0" -c "SELECT 1"`, `psql "$PROD_DATABASE_URL" -c "\d notes"`, "psql \"$PROD_DATABASE_URL\" -c 'EXPLAIN UPDATE notes SET a = 1'", "psql \"$PROD_DATABASE_URL\" -c 'EXPLAIN (COSTS OFF) UPDATE notes SET a = 1'",
	"ssh example-host psql <<'SQL'\nBEGIN;\nUPDATE notes SET a = 1;\nSELECT count(*) FROM notes;\nROLLBACK;\nSQL",
	"ssh example-host psql <<'SQL'\nCREATE TEMP TABLE x AS SELECT 1;\nINSERT INTO x VALUES (2);\nDROP TABLE x;\nSQL",
	"/x/example-psql.sh <<'SQL'\nSELECT 'UPDATE notes SET a = 1';\nSQL", "/x/example-psql.sh < unknown.sql", "bash /x/test-psql.sh <<< 'DROP TABLE x'", "vim /x/app-psql.sh <<< 'DROP TABLE x'", "cat /x/app-psql.sh",
	`psql -c "CREATE TABLE x (id int)"`, `psql -h localhost -d app_test -c "DROP TABLE x"`, "psql postgres://localhost:5432/app -c 'TRUNCATE x'", "docker exec -i example-test-pg psql -U postgres -c 'DROP DATABASE x'",
	`psql "$TEST_DATABASE_URL" -c "DELETE FROM x"`, "docker rm -f example-test-pg", "docker run -d --name mine postgres; docker rm -f mine", "docker rm -f mine 2>/dev/null; docker run --name mine postgres",
	"N=mine-$$; trap 'docker rm -f $N' EXIT; docker run --name $N postgres", "C=$(docker run -d postgres); docker stop $C", "docker compose -f test/compose.yml up -d",
	`N=mine; docker run -d --name $N postgres; docker exec $N psql -h 127.0.0.1 -U postgres -c "create table d(line text)"; docker rm -f $N`,
	"adb devices", "adb -s emulator-5554 install app.apk", "adb shell dumpsys package com.example.app", "bash tools/app-install/install.sh app.apk 8 9", "ssh example-phone 'pm path com.example.app'",
	// Only text.
	"cat > brief.md <<'EOF'\nThen run:\ngh workflow run test.yml --ref main\nsystemctl restart example\ndocker compose up -d\nEOF",
	"intelligence bot runs launch --turn x --workflow y --input @- <<'EOF'\nssh example-host 'docker restart example-app'\nUPDATE notes SET a = 1;\nEOF",
	"cat <<EOF | intelligence bot reply --text -\ndo not gh run rerun $RUN; systemctl stop example\nEOF",
	"grep -rn 'gh run rerun\\|systemctl restart' docs", `rg -n "docker compose up|coolify-tinker deploy|psql.*DELETE FROM" pages | head`, "git grep -n 'docker rm -f' origin/main -- internal",
	`intelligence bot message other --text "never gh run rerun: systemctl stop x; docker stop y"`, "git commit -m 'Restart: systemctl restart example; gh pr merge'", "echo 'docker stop example-app'", "echo gh run rerun 900",
	"python3 - <<'E'\nprint('docker stop example-app; systemctl stop example')\nE", "# gh run rerun 900\nls", "ls # docker stop example-app",
	"intelligence sql \"SELECT * FROM t WHERE text ILIKE '%systemctl restart%' OR text LIKE '%docker stop%'\"", "pdw sql 'SELECT 1' && pdw call docker__restart --data '{}'",
	"sed -i 's|systemctl stop|systemctl start|' notes.md", "ssh example-host \"grep -c 'docker stop' /var/log/x\"", "command -v docker systemctl gh", "which gh docker", "man systemctl",
	"for c in docker systemctl gh; do type $c; done", "git -C docker status", "cd docker && ls", "ls docker/stop", "watch -n5 docker ps", "xargs -n1 docker inspect < ids",
	// Commands that cannot be read, or whose words nobody knows.
	"gh run rerun 900 'oops", "docker $VERB example-app", "$CMD restart example", "",
	// Urgent safety is never held up.
	"URGENT_SAFETY='it deletes mail' ssh example-host 'docker stop example-app'", "export URGENT_SAFETY=yes; systemctl stop example",
}

func short(s string) string {
	if len(s) > 120 {
		s = s[:120] + "…"
	}
	return strings.ReplaceAll(s, "\n", "⏎")
}

func quoted(s string) string { return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'" }

// A refusal names something that the turn can use: a rerun alone has a fixed action.
func TestOnlyARerunIsSentToAFixedAction(t *testing.T) {
	for _, k := range Kinds {
		if s := k.Refusal(); strings.Contains(s, "fixed action") != (k == CIRetry) || strings.Contains(s, "Factory Task") == (k == CIRetry) {
			t.Errorf("%s says %q", k, s)
		}
	}
}

// Each command is refused as it is typed, over ssh, and in the ways agents wrap one.
func TestARefusedCommandIsRefusedHoweverItIsRun(t *testing.T) {
	for want, list := range refused {
		if s := want.Refusal(); s == "" || strings.Contains(s, "\n") || !strings.Contains(s, "use ") {
			t.Errorf("%s says %q", want, s)
		}
		for _, c := range list {
			ways := map[string]string{
				"typed":                c,
				"after another":        "cd /srv/bot; date -u && " + c,
				"in a subshell":        "(" + c + "\n)",
				"by bash -lc":          "/bin/bash -lc " + quoted(c),
				"over ssh":             "timeout -k 2 60 ssh -n -o BatchMode=yes -o ConnectTimeout=8 example-host " + quoted(c) + " 2>&1 | tail -5",
				"over ssh, by sh":      "ssh example-host bash -s <<'REMOTE'\n" + c + "\nREMOTE",
				"over ssh on its own":  "ssh -tt example-host <<'REMOTE'\n" + c + "\nREMOTE",
				"in a function":        "go() {\n" + c + "\n}\ngo",
				"in a loop, each host": "for h in a b; do ssh \"$h\" " + quoted(c) + " & done; wait",
			}
			for way, script := range ways {
				if got := Check(script); got != want {
					t.Errorf("%s: %s = %q, want %q", way, short(c), got, want)
				}
			}
		}
	}
}

func TestReadsOwnWorkAndTextAreFree(t *testing.T) {
	for _, c := range free {
		for way, script := range map[string]string{"typed": c, "after another": "cd /srv/bot; date -u\n" + c, "by bash -lc": "/bin/bash -lc " + quoted(c)} {
			if got := Check(script); got != None {
				t.Errorf("%s: %s = %q, want it to run", way, short(c), got)
			}
		}
		switch name, _, _ := strings.Cut(c, " "); name { // the reads, on another computer
		case "docker", "systemctl", "launchctl", "gh", "journalctl", "crontab":
			if script := "ssh -o BatchMode=yes example-host " + quoted("XDG_RUNTIME_DIR=/run/user/1000 sudo -n "+c); Check(script) != None {
				t.Errorf("over ssh: %s = %q, want it to run", short(c), Check(script))
			}
		}
	}
	// Text that holds every refused command, in a brief, a message and a search.
	for _, list := range refused {
		for _, c := range list {
			for way, script := range map[string]string{
				"a brief":   "cat > brief.md <<'BRIEF'\n" + c + "\nBRIEF\nwc brief.md",
				"a message": "intelligence bot reply --text " + quoted(c),
				"a search":  "grep -rnF " + quoted(c) + " pages | head",
				"a program": "python3 - <<'PY'\ns = '''" + c + "'''\nPY",
			} {
				if got := Check(script); got != None {
					t.Errorf("%s with %s = %q, want it to run", way, short(c), got)
				}
			}
		}
	}
}

func TestCheckEndsOnAnything(t *testing.T) {
	for _, s := range []string{
		"docker " + strings.Repeat("$(", 5000), "f() { f; f; }; f; docker stop x", strings.Repeat("(", 9000) + "docker", "docker <<", "docker <<''\nx", "echo x | docker exec x sh -os", "docker exec x bash -", "docker; case x in", "docker; if x", "docker; case x in (", "docker; (((", "gh 'x", "docker ${", "docker `", "docker $((", "docker\\", "docker \x00\xff",
		"docker stop " + strings.Repeat("a ", 400_000), "for i in $(seq 1); do docker ps; done " + strings.Repeat("\"x\" ", 100_000), "A=$A$A; docker $A", "f() { docker <<E\nE\n",
		"A=" + strings.Repeat("x", 100) + strings.Repeat("; A=$A$A", 60) + "; docker stop $A",
		strings.Repeat("f() { ssh h 'f; f'; f; f; }; ", 50) + "f; docker ps",
	} {
		began := time.Now()
		Check(s)
		if took := time.Since(began); took > 2*time.Second {
			t.Errorf("%s took %s", short(s), took)
		}
	}
}

func FuzzCheck(f *testing.F) {
	for _, list := range refused {
		for _, c := range list {
			f.Add(c)
		}
	}
	for _, c := range free {
		f.Add(c)
	}
	f.Fuzz(func(t *testing.T, s string) {
		slow := time.AfterFunc(3*time.Second, func() { panic("still at it: " + strconv.Quote(s)) })
		Check(s)
		slow.Stop()
	})
}
