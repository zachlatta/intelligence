package runner

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestBoxDiscardOnDocker(t *testing.T) {
	t.Parallel()
	if testing.Short() {
		t.Skip("requires Docker")
	}
	image := os.Getenv("INTELLIGENCE_BOT_GATE_IMAGE")
	if image == "" {
		t.Skip("needs a pinned local runner image")
	}
	if !imageRE.MatchString(image) {
		t.Fatal("need a digest-pinned local runner image")
	}
	dockerT(t, "image", "inspect", "--format", "{{.Id}}", image)
	dir := t.TempDir()
	repo := filepath.Join(dir, "app")
	if err := os.Mkdir(repo, 0700); err != nil {
		t.Fatal(err)
	}
	gitT(t, repo, "init", "-b", "main")
	write := func(file string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(repo, file), []byte("ignored\n"), 0600); err != nil {
			t.Fatal(err)
		}
	}
	write(".gitignore")
	gitT(t, repo, "add", ".gitignore")
	gitT(t, repo, "-c", "user.name=Test", "-c", "user.email=test@example.com", "commit", "-m", "Local")
	write("ignored")
	write("untracked")
	if err := os.WriteFile(filepath.Join(repo, ".gitignore"), []byte("ignored\nother\n"), 0600); err != nil {
		t.Fatal(err)
	}
	got := inspectBoxWork(context.Background(), Docker{}, dir, image)
	for _, want := range []string{"untracked", "ignored", "dirty", "unpushed"} {
		if !strings.Contains(got, want) {
			t.Errorf("missing %s in %q", want, got)
		}
	}
}
