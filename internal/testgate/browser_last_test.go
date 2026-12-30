package testgate

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// A local suite runs each package once, the browser tests alone after the rest and also when the rest failed,
// and fails when either part does.
func TestBrowserTestsRunLast(t *testing.T) {
	t.Parallel()
	const module = "github.com/zachlatta/intelligence/"
	for _, c := range []struct {
		name, fails, cpus string // the part that fails
		ok                bool
	}{{"passes", "none", "4", true}, {"the rest fails", "internal/web ", "24", false}, {"the browser tests fail", "browsertest", "4", false}} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			bin := t.TempDir()
			log := filepath.Join(bin, "log")
			// nproc can account for a container quota even when Go sees every host CPU.
			if err := os.WriteFile(filepath.Join(bin, "nproc"), []byte("#!/bin/sh\necho "+c.cpus+"\n"), 0o755); err != nil {
				t.Fatal(err)
			}
			fake := `#!/bin/sh
if [ "$1" = list ]; then printf '%s\n' ` + module + `internal/bot ` + module + `internal/web ` + module + `internal/web/browsertest; exit; fi
echo "$*" >> "` + log + `"
case "$* " in *"` + c.fails + `"*) exit 3 ;; esac
`
			if err := os.WriteFile(filepath.Join(bin, "go"), []byte(fake), 0o755); err != nil { //nolint:gosec // a command must be executable
				t.Fatal(err)
			}
			cmd := exec.Command("bash", filepath.Join("..", "..", "scripts", "browser-tests-last"), "go", "test", "-p", "12", "-parallel", "16",
				"-toolexec=env -u GOGC", "./internal/web", "./internal/web/browsertest", "./internal/bot", "./...")
			cmd.Env = append(os.Environ(), "PATH="+bin+string(filepath.ListSeparator)+os.Getenv("PATH"))
			if out, err := cmd.CombinedOutput(); (err == nil) != c.ok {
				t.Fatalf("it ended with %v:\n%s", err, out)
			}
			got, err := os.ReadFile(log)
			if err != nil {
				t.Fatal(err)
			}
			last := "test -p 12 -parallel 16 -toolexec=env -u GOGC "
			if c.cpus == "24" {
				last += "-parallel=8 "
			}
			want := "test -p 12 -parallel 16 -toolexec=env -u GOGC ./internal/web ./internal/bot " + module + "internal/bot " + module + "internal/web\n" + last + "./internal/web/browsertest\n"
			if string(got) != want {
				t.Errorf("it ran:\n%s\nwant:\n%s", got, strings.TrimSpace(want))
			}
		})
	}
}
