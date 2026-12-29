package cli

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"github.com/zachlatta/intelligence/internal/hostclient"
)

// ProvenPaseoCLIUsage is the help of `intelligence paseo proven-version`.
const ProvenPaseoCLIUsage = `usage: intelligence paseo proven-version [--installed <version>]

Prints the newest Paseo version a machine has proven, which new devbox and run images take: the
newer of
  - the newest stable version in "proven" of the Paseo updater's record on this host
    (~/.local/state/paseo-update/state.json);
  - the stable version that every connected machine runs now (host_status, read with this host's
    key), unless the record says the updater is still trying it.
A version under a hold of the updater (~/.config/paseo-update/holds/) is neither. Without a record
the machines alone decide, and it refuses (exit 1) when they differ, none is connected or the
server does not answer.

--installed also refuses (exit 1) unless <version>, what an image's own paseo --version printed, is
that version. A record or a hold that cannot be read is refused too: nothing is guessed.
`

// ProvenPaseoCLI is `intelligence paseo proven-version`, run by the image rebuilds
// (deploy/devbox/rebuild, deploy/runtime/rebuild) before the build and again before they publish.
func ProvenPaseoCLI(ctx context.Context, args []string, getenv func(string) string, stdout, stderr io.Writer, client *http.Client) int {
	return provenPaseoCLI(ctx, args, getenv, stdout, stderr, client, time.Now(), 5*time.Second)
}

func provenPaseoCLI(ctx context.Context, args []string, getenv func(string) string, stdout, stderr io.Writer, client *http.Client, now time.Time, retry time.Duration) int {
	flags := flag.NewFlagSet("paseo proven-version", flag.ContinueOnError)
	flags.SetOutput(io.Discard)
	installed := flags.String("installed", "", "refuse unless this is the proven version")
	if err := flags.Parse(args); err != nil || flags.NArg() > 0 {
		fmt.Fprint(stderr, ProvenPaseoCLIUsage)
		return 2
	}
	check := false
	flags.Visit(func(*flag.Flag) { check = true })
	proven, why, err := provenPaseo(ctx, getenv, client, now, retry)
	if err == nil && check {
		err = checkInstalledPaseo(strings.TrimSpace(*installed), proven)
	}
	if err != nil {
		fmt.Fprintln(stderr, "paseo proven-version:", err)
		return 1
	}
	fmt.Fprintf(stderr, "Paseo %s is proven: %s\n", proven, why)
	fmt.Fprintln(stdout, proven)
	return 0
}

func checkInstalledPaseo(installed, proven string) error {
	switch {
	case installed == proven:
		return nil
	case !paseoVersionRe.MatchString(installed):
		return fmt.Errorf("the image has no Paseo version: it says %q", installed)
	case !hostclient.PaseoVersionAtLeast(installed, proven):
		return fmt.Errorf("the image has Paseo %s, older than %s, which is proven", installed, proven)
	default:
		return fmt.Errorf("the image has Paseo %s, which has not been proven; %s is", installed, proven)
	}
}

var (
	stablePaseoRe  = regexp.MustCompile(`^(0|[1-9]\d{0,8})(\.(0|[1-9]\d{0,8})){2}$`)
	paseoVersionRe = regexp.MustCompile(`^\d{1,9}(\.\d{1,9}){2}(-[0-9A-Za-z.-]+)?$`)
)

// paseoUpdateRecord is what the updater's state.json says of releases.
type paseoUpdateRecord struct {
	Proven map[string]struct {
		Host string `json:"host"`
		At   string `json:"at"`
	} `json:"proven"`
	First map[string]string `json:"first"` // the machine that tries a release, kept after it is proven
}

// provenPaseo is the newest proven Paseo version and where that comes from. It errs rather than
// guess: an image with an unproven Paseo reaches every new machine and run.
func provenPaseo(ctx context.Context, getenv func(string) string, client *http.Client, now time.Time, retry time.Duration) (version, why string, err error) {
	record, path, err := readPaseoUpdateRecord(getenv)
	if err != nil {
		return "", "", err
	}
	held, err := heldPaseoVersions(getenv, now)
	if err != nil {
		return "", "", err
	}
	for v := range record.Proven {
		if stablePaseoRe.MatchString(v) && !held[v] && (version == "" || !hostclient.PaseoVersionAtLeast(version, v)) {
			version = v
		}
	}
	if version != "" {
		p := record.Proven[version]
		why = fmt.Sprintf("on %s at %s (%s)", p.Host, p.At, path)
	}
	running, machines, err := connectedPaseo(ctx, getenv, client, retry)
	switch {
	case err != nil:
		err = fmt.Errorf("what every connected machine runs is not known: %w", err)
	case held[running]:
		err = fmt.Errorf("the connected machines run Paseo %s, which is held", running)
	case record.First[running] != "" && record.Proven[running].Host == "":
		err = fmt.Errorf("the connected machines run Paseo %s, which is still being tried on %s", running, record.First[running])
	case version == "" || !hostclient.PaseoVersionAtLeast(version, running):
		return running, fmt.Sprintf("all %d connected machines run it", machines), nil
	}
	if version == "" {
		return "", "", fmt.Errorf("no version is proven: %s names none to take, and %w", path, err)
	}
	if err != nil {
		why += "; " + err.Error()
	}
	return version, why, nil
}

// readPaseoUpdateRecord reads the updater's state.json: empty when there is none, an error when it
// is not what the updater writes.
func readPaseoUpdateRecord(getenv func(string) string) (paseoUpdateRecord, string, error) {
	dir := getenv("PASEO_UPDATE_STATE_DIR") // the updater's own setting
	if dir == "" {
		dir = filepath.Join(getenv("HOME"), ".local", "state", "paseo-update")
	}
	path := filepath.Join(dir, "state.json")
	b, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return paseoUpdateRecord{}, path, nil
	}
	if err != nil {
		return paseoUpdateRecord{}, path, err
	}
	var record *paseoUpdateRecord
	if err := json.Unmarshal(b, &record); err != nil {
		return paseoUpdateRecord{}, path, fmt.Errorf("%s cannot be read: %w", path, err)
	}
	if record == nil {
		return paseoUpdateRecord{}, path, fmt.Errorf("%s has no record", path)
	}
	for v, p := range record.Proven {
		if _, err := time.Parse(time.RFC3339, p.At); err != nil || p.Host == "" || !paseoVersionRe.MatchString(v) {
			return paseoUpdateRecord{}, path, fmt.Errorf("%s: proven %q is not a version with its host and time", path, v)
		}
	}
	return *record, path, nil
}

// heldPaseoVersions are the versions under a hold of the updater. It writes one, and leaves any
// proven entry, when a machine rolls a version back because the server did not see it come back,
// or when the first machine to try a version rolls it back or fails its proof three times; a person
// can write one too. A later machine that rolls back because its own checks failed writes none: the
// version stays proven. The updater reads a hold it cannot read as one of every version, so that is
// an error here. Its old hold file, which only stops all updates, says nothing against a version.
func heldPaseoVersions(getenv func(string) string, now time.Time) (map[string]bool, error) {
	file := getenv("PASEO_UPDATE_HOLD_FILE") // the updater's own setting; holds/ is beside it
	if file == "" {
		file = filepath.Join(getenv("HOME"), ".config", "paseo-update", "hold")
	}
	dir := filepath.Join(filepath.Dir(file), "holds")
	entries, err := os.ReadDir(dir)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return nil, err
	}
	held := map[string]bool{}
	for _, e := range entries {
		if filepath.Ext(e.Name()) != ".json" {
			continue
		}
		path := filepath.Join(dir, e.Name())
		b, err := os.ReadFile(path)
		if errors.Is(err, fs.ErrNotExist) {
			continue // ended just now
		}
		if err != nil {
			return nil, err
		}
		var hold struct{ Version, Until string }
		if err := json.Unmarshal(b, &hold); err != nil {
			return nil, fmt.Errorf("%s cannot be read, so it holds every version: %w", path, err)
		}
		until, err := time.Parse(time.RFC3339, hold.Until)
		version := strings.TrimPrefix(hold.Version, "v")
		if err != nil || !paseoVersionRe.MatchString(version) {
			return nil, fmt.Errorf("%s has no usable version or end, so it holds every version", path)
		}
		if until.After(now) {
			held[version] = true
		}
	}
	return held, nil
}

const connectedPaseoSQL = `SELECT name, paseo_version FROM host_status WHERE online AND connected AND NOT archived ORDER BY name`

// connectedPaseo is the one stable Paseo version every connected machine runs, and how many do.
func connectedPaseo(ctx context.Context, getenv func(string) string, client *http.Client, retry time.Duration) (string, int, error) {
	server, key, err := hostConfig(getenv)
	if err != nil {
		return "", 0, err
	}
	api := imageAPI{server: strings.TrimRight(server, "/"), key: key, client: client}
	query, _ := json.Marshal(map[string]any{"query": connectedPaseoSQL, "limit": maxCLISQLLimit})
	var res struct {
		Rows      [][]*string `json:"rows"`
		Truncated bool        `json:"truncated"`
	}
	for try := 1; ; try++ { // a deploy restarts the server for a moment
		reqCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
		err := api.post(reqCtx, "/api/sql", query, http.StatusOK, &res)
		cancel()
		if err == nil {
			break
		}
		if try == 5 || ctx.Err() != nil {
			return "", 0, fmt.Errorf("host_status: %w", err)
		}
		select {
		case <-ctx.Done():
		case <-time.After(time.Duration(try) * retry):
		}
	}
	if res.Truncated {
		return "", 0, errors.New("host_status: too many machines in one answer")
	}
	if len(res.Rows) == 0 {
		return "", 0, errors.New("no machine is connected")
	}
	version := ""
	for _, row := range res.Rows {
		if len(row) != 2 || row[0] == nil {
			return "", 0, errors.New("host_status: unexpected answer")
		}
		v := ""
		if row[1] != nil {
			v = strings.TrimPrefix(*row[1], "v")
		}
		if !stablePaseoRe.MatchString(v) {
			return "", 0, fmt.Errorf("%s runs Paseo %q, not a stable release", *row[0], v)
		}
		if version != "" && v != version {
			return "", 0, fmt.Errorf("the connected machines are not all the same: %s runs Paseo %s, another one %s", *row[0], v, version)
		}
		version = v
	}
	return version, len(res.Rows), nil
}
