package hostclient

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/zachlatta/intelligence/internal/runner"
)

func TestMergeQueuePlanCommandIsChecked(t *testing.T) {
	t.Parallel()
	good := `{"remote":"https://github.com/acme/app","branch":"main","items":[{"runId":"` + rcRun + `","sha":"` + strings.Repeat("a", 40) + `","bundle":"` + rcRun + `","bytes":1,"sha256":"x"}]}`
	if _, err := ParseCommand(MergeQueuePlanKind, json.RawMessage(good)); err != nil {
		t.Fatal(err)
	}
	for name, args := range map[string]string{
		"no remote":     strings.Replace(good, "https://github.com/acme/app", "", 1),
		"an option":     strings.Replace(good, "https://github.com/acme/app", "--upload-pack=x", 1),
		"a bad branch":  strings.Replace(good, `"main"`, `"-x"`, 1),
		"no bundle":     strings.Replace(good, `"bundle":"`+rcRun, `"bundle":"../x`, 1),
		"a short sha":   strings.Replace(good, strings.Repeat("a", 40), "aaaa", 1),
		"another field": strings.Replace(good, `"branch"`, `"push":true,"branch"`, 1),
	} {
		if _, err := ParseCommand(MergeQueuePlanKind, json.RawMessage(args)); err == nil {
			t.Errorf("%s is taken", name)
		}
	}
	if _, err := (&Watcher{}).Execute(t.Context(), Command{ID: rcRun, Kind: MergeQueuePlanKind, Args: json.RawMessage(good)}); err == nil {
		t.Error("a host that plans nothing makes a plan")
	}
}

// A bundle that cannot be fetched, or is longer than was said, is no file the planner takes; and no
// error names its URL, which anyone could read it with.
func TestQueuePlannerFetchesWhatWasSaid(t *testing.T) {
	t.Parallel()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/long":
			_, _ = w.Write(make([]byte, 5000))
		case "/ok":
			_, _ = w.Write([]byte("0123456789"))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	p := &QueuePlanner{HTTP: srv.Client()}
	file := filepath.Join(t.TempDir(), "b")
	for _, tt := range []struct {
		url  string
		size int64
		says string
	}{{srv.URL + "/ok", 10, ""}, {srv.URL + "/long", 11, ""}, {srv.URL + "/gone?X-Amz-Signature=secret", 0, "404"}, {"http://127.0.0.1:1/x?X-Amz-Signature=secret", 0, "did not answer"}} {
		p.BundleURL = func(context.Context, string, string) (string, error) { return tt.url, nil }
		err := p.fetch(t.Context(), "c", "b", file, 10)
		if (err == nil) != (tt.says == "") || err != nil && (!strings.Contains(err.Error(), tt.says) || strings.Contains(err.Error(), "secret")) {
			t.Errorf("%s: %v", tt.url, err)
		}
		if err != nil {
			continue
		}
		if st, err := os.Stat(file); err != nil || st.Size() != tt.size {
			t.Errorf("%s: %v, %v", tt.url, st, err)
		}
	}
	p.BundleURL = func(context.Context, string, string) (string, error) { return "", errors.New("no such bundle") }
	if err := p.fetch(t.Context(), "c", "b", file, 10); err == nil {
		t.Error("a bundle with no URL is fetched")
	}
	if runner.MaxChangeBundle != 50<<20 {
		t.Errorf("the limit is %d", runner.MaxChangeBundle)
	}
}
