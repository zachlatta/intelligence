package web

import (
	"bufio"
	"context"
	"crypto/tls"
	"flag"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/zachlatta/intelligence/internal/cli"
	"github.com/zachlatta/intelligence/internal/db"
	"github.com/zachlatta/intelligence/internal/dbtest"
	"github.com/zachlatta/intelligence/internal/gitcredential"
	"github.com/zachlatta/intelligence/internal/web/webtest"
)

func TestMain(m *testing.M) {
	if op := os.Getenv(gitCredentialShimEnv); op != "" { // git in a run container, through installGitCredentialShim
		os.Exit(gitcredential.Run(context.Background(), []string{op}, os.Getenv, os.Stdin, os.Stdout, os.Stderr, time.Now))
	}
	if os.Getenv(pdwCallerEnv) != "" { // a command a bot's agent runs (bot_pdw_identity_e2e_test.go)
		os.Exit(pdwCaller())
	}
	if len(os.Args) > 1 {
		switch os.Args[1] {
		case "workflow": // `intelligence workflow`, which a test runs as a process or the CLI itself starts
			// The fake object storage's certificate is no one's.
			client := &http.Client{Transport: &http.Transport{TLSClientConfig: &tls.Config{InsecureSkipVerify: true}}} //nolint:gosec // tests only
			os.Exit(cli.CLI(context.Background(), os.Args[2:], os.Getenv, os.Stdin, os.Stdout, os.Stderr, client))
		case "schedule", "schedules": // `intelligence schedule`, invoked by schedule end-to-end tests without rebuilding cmd/intelligence
			os.Exit(cli.ScheduleCLI(context.Background(), os.Args[2:], os.Getenv, os.Stdin, os.Stdout, os.Stderr, http.DefaultClient))
		}
	}
	if groups, err := strconv.Atoi(os.Getenv("INTELLIGENCE_WEB_GROUPS")); err == nil && groups >= 2 && groups <= 4 {
		flag.Parse()
		parallel, err := strconv.Atoi(flag.Lookup("test.parallel").Value.String())
		if err == nil && parallel >= groups && flag.Lookup("test.run").Value.String() == "" && flag.Lookup("test.skip").Value.String() == "" {
			os.Exit(runWebGroups(parallel, groups))
		}
	}
	webtest.UseBrowserHelp("testdata")
	code := dbtest.RunWithTemplate(m)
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
// Subtests stay with their parent. Each process owns its pool and heap budget.
func webGroups(parallel int) []webGroup {
	return webGroupsN(parallel, 2)
}

func webGroupsN(parallel, count int) []webGroup {
	var specs []webGroup
	switch count {
	case 3:
		specs = []webGroup{
			{run: "^TestA"},
			{run: "^Test[B-O]"},
			{skip: "^Test[A-O]"},
		}
	case 4:
		specs = []webGroup{
			{run: "^TestA[A-Za-g]"},
			{run: "^Test[A-D]", skip: "^TestA[A-Za-g]"},
			{run: "^Test[E-NST]"},
			{skip: "^Test[A-NST]"},
		}
	default:
		// TestA* and TestB* account for nearly half of internal/web test work;
		// splitting at A-D vs the rest balances the two groups close to 50/50.
		const first = "^Test[A-D]"
		specs = []webGroup{
			{run: first},
			{skip: first},
		}
	}
	base, rem := parallel/len(specs), parallel%len(specs)
	for i := range specs {
		specs[i].parallel = base
		if i < rem {
			specs[i].parallel++
		}
	}
	return specs
}

// extractTestLogFile removes any -test.testlogfile flag from args and returns the
// remaining args along with the last testlogfile path specified (if any).
func extractTestLogFile(args []string) (clean []string, logFile string) {
	clean = make([]string, 0, len(args))
	for i := 0; i < len(args); i++ {
		arg := args[i]
		if v, ok := strings.CutPrefix(arg, "-test.testlogfile="); ok {
			logFile = v
			continue
		}
		if v, ok := strings.CutPrefix(arg, "--test.testlogfile="); ok {
			logFile = v
			continue
		}
		if (arg == "-test.testlogfile" || arg == "--test.testlogfile") && i+1 < len(args) {
			logFile = args[i+1]
			i++
			continue
		}
		clean = append(clean, arg)
	}
	return clean, logFile
}

// mergeTestLogFiles combines per-group go test cache log files into dst with a single
// "# test log" header and deduplicated entries, preserving order.
func mergeTestLogFiles(dst string, sources []string) error {
	var (
		hasHeader bool
		seen      = make(map[string]struct{})
		lines     []string
	)
	for _, src := range sources {
		f, err := os.Open(src)
		if err != nil {
			if os.IsNotExist(err) {
				continue
			}
			return err
		}
		sc := bufio.NewScanner(f)
		sc.Buffer(make([]byte, 0, 64*1024), 4*1024*1024)
		for sc.Scan() {
			line := sc.Text()
			if line == "" {
				continue
			}
			if line == "# test log" {
				hasHeader = true
				continue
			}
			if _, dup := seen[line]; dup {
				continue
			}
			seen[line] = struct{}{}
			lines = append(lines, line)
		}
		scanErr := sc.Err()
		closeErr := f.Close()
		if scanErr != nil {
			return scanErr
		}
		if closeErr != nil {
			return closeErr
		}
	}
	var out strings.Builder
	if hasHeader {
		out.WriteString("# test log\n")
	}
	for _, line := range lines {
		out.WriteString(line)
		out.WriteByte('\n')
	}
	return os.WriteFile(dst, []byte(out.String()), 0o600)
}

func runWebGroups(parallel, count int) int {
	binary, err := os.Executable()
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	baseArgs, parentLog := extractTestLogFile(os.Args[1:])
	groups := webGroupsN(parallel, count)
	var childLogs []string
	if parentLog != "" {
		tmpDir, err := os.MkdirTemp("", "web-testlog-*")
		if err != nil {
			fmt.Fprintln(os.Stderr, err)
			return 1
		}
		defer func() { _ = os.RemoveAll(tmpDir) }()
		childLogs = make([]string, len(groups))
		for i := range groups {
			childLogs[i] = filepath.Join(tmpDir, fmt.Sprintf("group-%d.txt", i))
		}
	}
	var wg sync.WaitGroup
	failures := make([]error, len(groups))
	for i, group := range groups {
		wg.Go(func() {
			args := append([]string{}, baseArgs...)
			if len(childLogs) > 0 {
				args = append(args, "-test.testlogfile="+childLogs[i])
			}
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
	if parentLog != "" {
		if err := mergeTestLogFiles(parentLog, childLogs); err != nil {
			fmt.Fprintf(os.Stderr, "merge web test log files: %v\n", err)
			return 1
		}
	}
	return 0
}
