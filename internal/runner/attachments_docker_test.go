package runner_test

import (
	"bytes"
	"encoding/json"
	"fmt"
	"image"
	"image/png"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/zachlatta/intelligence/internal/attachment"
	"github.com/zachlatta/intelligence/internal/hostclient"
	"github.com/zachlatta/intelligence/internal/runner"
)

// readerModel has its agent print each text file its messages name, as they name it, and keeps what it is sent.
type readerModel struct {
	mu   sync.Mutex
	sent []byte
}

var namedFile = regexp.MustCompile(regexp.QuoteMeta(attachment.Dir) + `/[0-9a-f-]+\.txt`)

func (m *readerModel) saw(text string) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	return bytes.Contains(m.sent, []byte(text))
}

func (m *readerModel) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	b, _ := io.ReadAll(r.Body)
	type o = map[string]any
	if !strings.HasSuffix(r.URL.Path, "/v1/messages") {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(o{"input_tokens": 1, "data": []o{}, "models": []o{}})
		return
	}
	m.mu.Lock()
	m.sent = append(m.sent, b...)
	m.mu.Unlock()
	block, delta, stop := o{"type": "text", "text": ""}, o{"type": "text_delta", "text": "Done."}, "end_turn"
	if files := namedFile.FindAllString(string(b), -1); files != nil && bytes.Contains(b, []byte(`"name":"Bash"`)) {
		if file := files[len(files)-1]; !bytes.Contains(b, []byte("cat "+file)) { // its last call
			input, _ := json.Marshal(o{"command": "cat " + file, "description": "Read the file"})
			block = o{"type": "tool_use", "id": fmt.Sprintf("toolu_%d", time.Now().UnixNano()), "name": "Bash", "input": o{}}
			delta, stop = o{"type": "input_json_delta", "partial_json": string(input)}, "tool_use"
		}
	}
	w.Header().Set("Content-Type", "text/event-stream")
	for _, e := range []o{
		{"type": "message_start", "message": o{"id": fmt.Sprintf("msg_%d", time.Now().UnixNano()), "type": "message", "role": "assistant", "model": "claude-opus-5-5",
			"content": []o{}, "stop_reason": nil, "stop_sequence": nil, "usage": o{"input_tokens": 5, "output_tokens": 1}}},
		{"type": "content_block_start", "index": 0, "content_block": block}, {"type": "content_block_delta", "index": 0, "delta": delta},
		{"type": "content_block_stop", "index": 0}, {"type": "message_delta", "delta": o{"stop_reason": stop, "stop_sequence": nil}, "usage": o{"output_tokens": 7}},
		{"type": "message_stop"},
	} {
		b, _ := json.Marshal(e)
		_, _ = fmt.Fprintf(w, "event: %s\ndata: %s\n\n", e["type"], b)
	}
}

// inRun runs a shell command in a run's container as its agents do, from its checkout.
func inRun(t *testing.T, container, command string) []byte {
	t.Helper()
	out, err := exec.Command("docker", "exec", "--user", fmt.Sprint(os.Getuid()), "--workdir", runner.WorkDir+"/app", container, "sh", "-ec", command).Output()
	if err != nil {
		t.Fatalf("%s: %v", command, err)
	}
	return out
}

// TestAttachmentsOnDocker gives a V2 run's real agent files for real, with its start and with a message: it opens each
// by the path its text has, no checkpoint takes them, a link out of the run's directory leads nowhere, and they go with the
// container. It needs what TestABotsSessionOnDocker needs.
//
//	INTELLIGENCE_NETFW_NFT="sudo -n nft" go test -run TestAttachmentsOnDocker -v ./internal/runner
func TestAttachmentsOnDocker(t *testing.T) {
	imageRef := runtimeImage(t)
	model := &readerModel{}
	host := runner.NewBotTurnsOnDocker(t, model)
	run, _ := host.Turn(t)
	work := filepath.Join(host.State, strings.ReplaceAll(run, "-", "")[:12], "work")
	src := t.TempDir()
	for _, args := range [][]string{
		{"init", "-q", "-b", "main", src},
		{"-C", src, "-c", "user.name=t", "-c", "user.email=t@example.com", "commit", "-q", "--allow-empty", "-m", "start"},
		{"clone", "-q", "--bare", src, filepath.Join(work, "app.git")},
	} {
		if out, err := exec.Command("git", args...).CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v: %s", args, err, out)
		}
	}
	created, err := host.Create(t.Context(), runner.CreateSpec{RunID: run, Image: imageRef, Repo: "file:///work/app.git", Branch: "wf-task-1",
		CPUs: 2, MemoryMB: 2048, Providers: []string{"claude"}, NoRestore: true})
	if err != nil {
		t.Fatal(err)
	}
	w := &hostclient.Watcher{RunContainers: host.Manager}
	execute := func(kind string, args any) (hostclient.CommandResult, error) {
		t.Helper()
		raw, err := json.Marshal(args)
		if err != nil {
			t.Fatal(err)
		}
		if raw, err = hostclient.WithRunContainer(raw, run); err != nil {
			t.Fatal(err)
		}
		return w.Execute(t.Context(), hostclient.Command{ID: runner.RandomRunID(t), Kind: kind, Args: raw})
	}
	opened := func(what, text string) {
		t.Helper()
		for deadline := time.Now().Add(2 * time.Minute); !model.saw(text); time.Sleep(100 * time.Millisecond) {
			if time.Now().After(deadline) {
				t.Fatalf("the agent never opened %s", what)
			}
		}
	}
	file := func(text string) attachment.Image {
		return attachment.Image{ID: runner.RandomRunID(t), Name: "note.txt", MediaType: "text/plain", Data: []byte(text)}
	}
	var pixels bytes.Buffer
	if err := png.Encode(&pixels, image.NewRGBA(image.Rect(0, 0, 2, 2))); err != nil {
		t.Fatal(err)
	}
	shot := attachment.Image{ID: runner.RandomRunID(t), Name: "shot.png", MediaType: "image/png", Data: pixels.Bytes()}

	first := file("the first word is maple")
	res, err := execute(hostclient.CreateWorkspaceKind, hostclient.CreateWorkspaceArgs{Cwd: "/work/app", Agent: &hostclient.CreateAgentArgs{
		Provider: "claude", Model: "claude-opus-5-5", Mode: "bypassPermissions", Prompt: "Read " + first.Path(), Attachments: []attachment.Image{shot, first}}})
	if err != nil {
		t.Fatal(err)
	}
	opened("the file of its start", "the first word is maple")
	if got := inRun(t, created.Container, "cat "+shot.Path()); !bytes.Equal(got, shot.Data) {
		t.Fatalf("the image has %d bytes in the container, want %d", len(got), len(shot.Data))
	}
	second := file("the second word is birch")
	if _, err := execute(hostclient.SendMessageKind, hostclient.AgentArgs{AgentID: res.AgentID, Text: "Read " + second.Path(), Attachments: []attachment.Image{second}}); err != nil {
		t.Fatal(err)
	}
	opened("the file of its message", "the second word is birch")

	if got := inRun(t, created.Container, "git status --porcelain --untracked-files=all"); len(got) != 0 {
		t.Fatalf("git status: %s", got)
	}
	cp, err := host.Checkpoint(t.Context(), run, "manual", nil)
	if err != nil || cp.CheckpointID != "" || cp.Delivery == nil || cp.Delivery.Uncommitted != 0 {
		t.Fatalf("checkpoint %+v %v, want nothing to keep", cp, err)
	}

	outside := t.TempDir()
	inRun(t, created.Container, "mv .factory-scratch ../moved; ln -s '"+outside+"' .factory-scratch")
	third := file("the third word is cedar")
	if _, err := execute(hostclient.SendMessageKind, hostclient.AgentArgs{AgentID: res.AgentID, Text: "Read " + third.Path(), Attachments: []attachment.Image{third}}); err == nil {
		t.Fatal("a file went through a link out of the run's directory")
	}
	if left, err := os.ReadDir(outside); err != nil || len(left) != 0 {
		t.Fatalf("outside the run's directory: %v %v", left, err)
	}

	if _, err := host.Remove(t.Context(), run, true); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Dir(work)); !os.IsNotExist(err) {
		t.Fatalf("the run's directory outlived its container: %v", err)
	}
}
