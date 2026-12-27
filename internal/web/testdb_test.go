package web

import (
	"context"
	"crypto/tls"
	"flag"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"strconv"
	"sync"
	"testing"
	"time"

	"github.com/zachlatta/intelligence/internal/db"
	"github.com/zachlatta/intelligence/internal/dbtest"
	"github.com/zachlatta/intelligence/internal/gitcredential"
	"github.com/zachlatta/intelligence/internal/web/webtest"
	"github.com/zachlatta/intelligence/internal/workflow"
)

func TestMain(m *testing.M) {
	if op := os.Getenv(gitCredentialShimEnv); op != "" { // git in a run container, through installGitCredentialShim
		os.Exit(gitcredential.Run(context.Background(), []string{op}, os.Getenv, os.Stdin, os.Stdout, os.Stderr, time.Now))
	}
	if len(os.Args) > 1 && os.Args[1] == "workflow" { // `intelligence workflow`, which a test runs as a process or the CLI itself starts
		// The fake object storage's certificate is no one's.
		client := &http.Client{Transport: &http.Transport{TLSClientConfig: &tls.Config{InsecureSkipVerify: true}}} //nolint:gosec // tests only
		os.Exit(workflow.CLI(context.Background(), os.Args[2:], os.Getenv, os.Stdin, os.Stdout, os.Stderr, client))
	}
	if os.Getenv("INTELLIGENCE_WEB_GROUPS") == "2" {
		flag.Parse()
		parallel, err := strconv.Atoi(flag.Lookup("test.parallel").Value.String())
		if err == nil && parallel >= 2 && flag.Lookup("test.run").Value.String() == "" && flag.Lookup("test.skip").Value.String() == "" {
			os.Exit(runWebGroups(parallel))
		}
	}
	webtest.UseBrowserHelp("testdata")
	code := dbtest.RunWithTemplate(m)
	if cliDir != "" {
		_ = os.RemoveAll(cliDir)
	}
	if v2BareTmplRoot != "" {
		_ = os.RemoveAll(v2BareTmplRoot)
	}
	if signoffTmplRoot != "" {
		_ = os.RemoveAll(signoffTmplRoot)
	}
	os.Exit(code)
}

func TestDatabaseFixturesAreIsolated(t *testing.T) {
	t.Parallel()
	first := dbtest.New(t)
	fixtureFor(t, first)
	second := dbtest.New(t)
	var firstMigration, secondMigration time.Time
	query := "SELECT min(applied_at) FROM schema_migrations"
	if err := first.Owner.QueryRow(t.Context(), query).Scan(&firstMigration); err != nil {
		t.Fatal(err)
	}
	if err := second.Owner.QueryRow(t.Context(), query).Scan(&secondMigration); err != nil {
		t.Fatal(err)
	}
	if !firstMigration.Equal(secondMigration) {
		t.Errorf("fixtures reapplied migrations (%v and %v)", firstMigration, secondMigration)
	}
	var accounts int
	if err := second.Owner.QueryRow(t.Context(), "SELECT count(*) FROM accounts").Scan(&accounts); err != nil || accounts != 0 {
		t.Fatalf("fresh database has %d accounts, error %v", accounts, err)
	}
	if first.Name == second.Name || first.Role == second.Role {
		t.Fatal("test databases and reader roles must be distinct")
	}
	if err := db.CheckContract(t.Context(), second.Owner, second.Readonly); err != nil {
		t.Fatal(err)
	}
}

type webGroup struct {
	run, skip string
	parallel  int
}

// Use complementary filters so a new top-level test always belongs to one group.
// Subtests stay with their parent. Each process owns its pool and race detector.
func webGroups(parallel int) []webGroup {
	const first = "^Test[A-L]"
	return []webGroup{
		{run: first, parallel: parallel / 2},
		{skip: first, parallel: parallel - parallel/2},
	}
}

func runWebGroups(parallel int) int {
	binary, err := os.Executable()
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	var wg sync.WaitGroup
	var failures [2]error
	for i, group := range webGroups(parallel) {
		wg.Go(func() {
			args := append([]string{}, os.Args[1:]...)
			args = append(args, "-test.run="+group.run, "-test.skip="+group.skip, "-test.parallel="+strconv.Itoa(group.parallel))
			cmd := exec.Command(binary, args...)
			cmd.Env = append(os.Environ(), "INTELLIGENCE_WEB_GROUPS=1")
			cmd.Stdout, cmd.Stderr = os.Stdout, os.Stderr
			failures[i] = cmd.Run()
		})
	}
	wg.Wait()
	for i, failure := range failures {
		if failure != nil {
			fmt.Fprintf(os.Stderr, "web group %d: %v\n", i+1, failure)
			return 1
		}
	}
	return 0
}
