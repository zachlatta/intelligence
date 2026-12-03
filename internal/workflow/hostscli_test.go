package workflow

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestHostsCLIDevboxAddRepoAndVerify(t *testing.T) {
	t.Parallel()

	keyFile := filepath.Join(t.TempDir(), "host.key")
	if err := os.WriteFile(keyFile, []byte("test-host-key\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	var gotPath, gotAuth string
	var gotBody map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		gotAuth = r.Header.Get("Authorization")
		gotBody = nil
		_ = json.NewDecoder(r.Body).Decode(&gotBody)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"ok":true}`))
	}))
	defer srv.Close()

	getenv := func(k string) string {
		switch k {
		case "HOST_SERVER":
			return srv.URL
		case "HOST_KEY_FILE":
			return keyFile
		default:
			return ""
		}
	}

	var out, errBuf bytes.Buffer
	code := HostsCLI(context.Background(), []string{"add-repo", "burst-1", "acme/app", "--dir", "/w/app"}, getenv, &out, &errBuf, srv.Client())
	if code != 0 {
		t.Fatalf("add-repo exit %d, stderr=%q", code, errBuf.String())
	}
	if gotPath != "/api/devboxes/burst-1/repos" || gotAuth != "Bearer test-host-key" {
		t.Fatalf("path=%q auth=%q", gotPath, gotAuth)
	}
	if gotBody["repo"] != "acme/app" || gotBody["directory"] != "/w/app" {
		t.Fatalf("body=%+v", gotBody)
	}

	out.Reset()
	errBuf.Reset()
	code = HostsCLI(context.Background(), []string{"verify", "burst-1"}, getenv, &out, &errBuf, srv.Client())
	if code != 0 {
		t.Fatalf("verify exit %d, stderr=%q", code, errBuf.String())
	}
	if gotPath != "/api/devboxes/burst-1/verify" {
		t.Fatalf("verify path=%q", gotPath)
	}

	errBuf.Reset()
	if code := HostsCLI(context.Background(), []string{"add-repo", "burst-1"}, getenv, &out, &errBuf, srv.Client()); code != 2 {
		t.Fatalf("missing repo exit %d, want 2", code)
	}
	if !strings.Contains(errBuf.String(), "add-repo") {
		t.Fatalf("stderr = %q", errBuf.String())
	}
}
