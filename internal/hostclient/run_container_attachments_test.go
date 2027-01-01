package hostclient

import (
	"bytes"
	"encoding/json"
	"image"
	"image/png"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/zachlatta/intelligence/internal/attachment"
	"github.com/zachlatta/intelligence/internal/paseo"
	"github.com/zachlatta/intelligence/internal/paseo/paseotest"
)

// runAttachments is a run whose work directory on the host is work, with an image and a file to send its agents.
type runAttachments struct {
	t        *testing.T
	d        *paseotest.Daemon
	w        *Watcher
	work     string
	img, csv attachment.Image
}

func newRunAttachments(t *testing.T) *runAttachments {
	t.Helper()
	var data bytes.Buffer
	if err := png.Encode(&data, image.NewRGBA(image.Rect(0, 0, 2, 2))); err != nil {
		t.Fatal(err)
	}
	r := &runAttachments{t: t, d: paseotest.New(t, paseoTestToken), work: filepath.Join(t.TempDir(), "work"),
		img: attachment.Image{ID: "00000000-0000-4000-8000-000000000001", Data: data.Bytes(), MediaType: "image/png", Name: "shot.png"},
		csv: attachment.Image{ID: "00000000-0000-4000-8000-000000000002", Data: []byte("a,b\n1,2\n"), MediaType: "text/csv", Name: "numbers.csv"}}
	rc := &paseoRunContainers{daemons: map[string]*paseotest.Daemon{rcRun: r.d}, clients: map[string]*paseo.Client{}}
	rc.work = r.work
	t.Cleanup(func() {
		for _, c := range rc.clients {
			c.Close()
		}
	})
	r.w = &Watcher{RunContainers: rc}
	for _, dir := range []string{"app", "home"} {
		if err := os.MkdirAll(filepath.Join(r.work, dir), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	return r
}

func (r *runAttachments) execute(kind string, args any) (CommandResult, error) {
	r.t.Helper()
	raw, err := json.Marshal(args)
	if err != nil {
		r.t.Fatal(err)
	}
	if raw, err = WithRunContainer(raw, rcRun); err != nil {
		r.t.Fatal(err)
	}
	return r.w.Execute(r.t.Context(), Command{ID: r.t.Name() + time.Now().String(), Kind: kind, Args: raw})
}

// has checks that img's copy is in dir, a directory of the run's work directory, where its agents look for it.
func (r *runAttachments) has(dir string, img attachment.Image) {
	r.t.Helper()
	path := filepath.Join(r.work, dir, img.Path())
	if got, err := os.ReadFile(path); err != nil || !bytes.Equal(got, img.Data) {
		r.t.Fatalf("%s in %s: %v", img.Name, dir, err)
	}
	if st, err := os.Stat(path); err != nil || st.Mode().Perm() != 0o600 {
		r.t.Fatalf("%s: %v %v", img.Name, st, err)
	}
}

func (r *runAttachments) sent() int { return len(r.d.Requests("send_agent_message_request")) }

// An attachment reaches a V2 run's agents as a V1 run's: under its name in the agent's working directory, before the
// agent starts or gets the message. Git does not see it, so no checkpoint, commit or sign-off takes it along.
func TestAttachmentsReachTheRunsContainer(t *testing.T) {
	t.Parallel()
	r := newRunAttachments(t)
	if out, err := exec.Command("git", "-C", filepath.Join(r.work, "app"), "init", "-q").CombinedOutput(); err != nil {
		t.Fatalf("git init: %v: %s", err, out)
	}

	if _, err := r.execute(CreateAgentKind, CreateAgentArgs{Cwd: "/work/home", Provider: "claude", Prompt: "See " + r.img.Path(),
		Attachments: []attachment.Image{r.img}}); err != nil {
		t.Fatal(err)
	}
	r.has("home", r.img)
	res, err := r.execute(CreateWorkspaceKind, CreateWorkspaceArgs{Cwd: "/work/app", Agent: &CreateAgentArgs{Provider: "claude", Prompt: "See " + r.img.Path(),
		Attachments: []attachment.Image{r.img}}})
	if err != nil || res.AgentID == "" {
		t.Fatalf("%+v %v", res, err)
	}
	r.has("app", r.img)

	for i, behavior := range []string{Steer, Interrupt, Steer} { // the third brings a file the directory has
		if _, err := r.execute(SendMessageKind, AgentArgs{AgentID: res.AgentID, Text: "Read " + r.csv.Path(), Behavior: behavior,
			Attachments: []attachment.Image{r.csv}}); err != nil {
			t.Fatal(err)
		}
		if r.sent() != i+1 {
			t.Fatalf("%d messages sent, want %d", r.sent(), i+1)
		}
	}
	r.has("app", r.csv)
	if out, err := exec.Command("git", "-C", filepath.Join(r.work, "app"), "status", "--porcelain", "--untracked-files=all").CombinedOutput(); err != nil || len(out) != 0 {
		t.Fatalf("git status: %v: %s", err, out)
	}
}

// The run's agents may have put anything in its work directory. An attachment that would leave it is not written, and its
// message is not sent.
func TestAttachmentsStayInTheRunsFolder(t *testing.T) {
	t.Parallel()
	link := func(t *testing.T, to, at string) {
		t.Helper()
		if err := os.MkdirAll(filepath.Dir(at), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(to, at); err != nil {
			t.Fatal(err)
		}
	}
	for name, tc := range map[string]struct {
		cwd     string
		arrange func(t *testing.T, r *runAttachments, outside string)
	}{
		"a linked scratch directory": {"/work/app", func(t *testing.T, r *runAttachments, outside string) {
			link(t, outside, filepath.Join(r.work, "app", ".factory-scratch"))
		}},
		"a relative link out": {"/work/app", func(t *testing.T, r *runAttachments, _ string) {
			link(t, "../../../outside", filepath.Join(r.work, "app", attachment.Dir))
		}},
		"a linked checkout": {"/work/app", func(t *testing.T, r *runAttachments, outside string) {
			if err := os.Remove(filepath.Join(r.work, "app")); err != nil {
				t.Fatal(err)
			}
			link(t, outside, filepath.Join(r.work, "app"))
		}},
		"a linked file": {"/work/app", func(t *testing.T, r *runAttachments, outside string) {
			link(t, filepath.Join(outside, "new"), filepath.Join(r.work, "app", r.csv.Path()))
		}},
		"a pipe no one writes to": {"/work/app", func(t *testing.T, r *runAttachments, _ string) {
			path := filepath.Join(r.work, "app", r.csv.Path())
			if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
				t.Fatal(err)
			}
			if err := syscall.Mkfifo(path, 0o600); err != nil {
				t.Fatal(err)
			}
		}},
		"an agent outside the work directory": {"/tmp", func(*testing.T, *runAttachments, string) {}},
		"a directory above it":                {"/work/../outside", func(*testing.T, *runAttachments, string) {}},
		"an agent with no directory":          {"", func(*testing.T, *runAttachments, string) {}},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			r := newRunAttachments(t)
			outside := filepath.Join(filepath.Dir(r.work), "outside")
			if err := os.Mkdir(outside, 0o700); err != nil {
				t.Fatal(err)
			}
			tc.arrange(t, r, outside)
			ag := paseotest.Agent("a1", "w1", "idle")
			ag["cwd"] = tc.cwd
			r.d.SetAgents(ag)
			if _, err := r.execute(SendMessageKind, AgentArgs{AgentID: "a1", Text: "Read " + r.csv.Path(), Attachments: []attachment.Image{r.csv}}); err == nil {
				t.Fatal("the message was sent")
			} else if strings.Contains(err.Error(), "deadline") {
				t.Fatal(err)
			}
			if r.sent() != 0 {
				t.Fatal("the message was sent without its file")
			}
			if left, err := os.ReadDir(outside); err != nil || len(left) != 0 {
				t.Fatalf("outside the run's directory: %v %v", left, err)
			}
		})
	}
}
