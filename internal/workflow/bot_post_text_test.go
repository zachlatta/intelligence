package workflow

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// What a bot posts may start with a mention, which is no file name: comms post and reply send it as it is.
// A file is still read, whatever its name, and one that cannot be read posts nothing.
// Not parallel: changes the working directory to exercise relative file names.
func TestBotPostTextStartsWithAMentionOrAFile(t *testing.T) {
	var sent []map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		var body map[string]any
		_ = json.Unmarshal(b, &body)
		sent = append(sent, body)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{}`))
	}))
	t.Cleanup(srv.Close)
	dir := t.TempDir()
	t.Chdir(dir) // file names are relative to it, so this test is not parallel
	for name, content := range map[string]string{
		"host.key": "test-host-key\n", "note.md": "From the file.\n", "my note.md": "From the file with a space.\n",
		"example-bot is here": "From the file named like a mention.\n", "empty.md": "\n",
	} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	for _, name := range []string{"folder", "example-folder now"} {
		if err := os.Mkdir(filepath.Join(dir, name), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	env := map[string]string{"HOME": dir, "HOST_SERVER": srv.URL, "HOST_KEY_FILE": filepath.Join(dir, "host.key")}
	run := func(stdin string, args ...string) (int, string) {
		var out, errBuf bytes.Buffer
		code := BotCLI(context.Background(), args, func(k string) string { return env[k] }, strings.NewReader(stdin), &out, &errBuf, srv.Client())
		first, _, _ := strings.Cut(errBuf.String(), "\n\n") // what is wrong, above the usage
		return code, first
	}
	lines := "@example-bot please look at these:\n" + strings.Repeat("- a line of the message, with a file/path.md in it\n", 120)
	if len(lines) < 5000 {
		t.Fatalf("the long message has only %d characters", len(lines))
	}
	missing := filepath.Join(dir, "gone", "x")
	const hint = "to post text that starts with @, use --text - and standard input"

	for _, cmd := range [][]string{{"comms", "post", "--topic", "Plan"}, {"reply"}} {
		cmd = append(cmd, "--turn", testTurn, "--text")
		name := strings.Join(cmd[:len(cmd)-3], " ")
		for _, c := range []struct{ text, stdin, want string }{
			{text: "@example-bot hello"},
			{text: "@_example-bot fyi"},
			{text: "@owner, which one?"},
			{text: "@Owner which one?"},
			{text: "@example-bot: hi"},
			{text: "@example-bot\nhi"},
			{text: "@example-bot... are you there?"},
			{text: "@example-bot?"},
			{text: "@example-folder now"}, // a folder is no file
			{text: lines},
			{text: "@example-bot " + strings.Repeat("long ", 1100)}, // one line, longer than any path
			{text: "Ask @example-bot"},
			{text: "@note.md", want: "From the file."},
			{text: "@" + filepath.Join(dir, "note.md"), want: "From the file."},
			{text: "@my note.md", want: "From the file with a space."},
			{text: "@example-bot is here", want: "From the file named like a mention."},
			{text: "-", stdin: "@notes from standard input\n", want: "@notes from standard input"},
		} {
			want := c.want
			if want == "" {
				want = c.text
			}
			sent = nil
			code, errOut := run(c.stdin, append(cmd, c.text)...)
			if code != 0 || len(sent) != 1 || sent[0]["text"] != want {
				t.Errorf("%s %.60q: exit %d, sent %.200v, want the text %.60q (%.200s)", name, c.text, code, sent, want, errOut)
			}
		}
		for _, text := range []string{"@notes.md", "@./notes", "@" + missing, "@notes", "@notes ", "@_notes", "@gone/", "@notes.md is what I read",
			"@folder", "@./" + strings.Repeat("long ", 1100)} {
			sent = nil
			code, errOut := run("", append(cmd, text)...)
			if code != 2 || len(sent) != 0 {
				t.Errorf("%s %.60q: exit %d, sent %.200v, want an error and nothing sent", name, text, code, sent)
			}
			if !strings.Contains(errOut, text[1:]) || !strings.Contains(errOut, hint) {
				t.Errorf("%s %.60q: the error does not name the file and the way out: %.300s", name, text, errOut)
			}
		}
		sent = nil
		if code, errOut := run("", append(cmd, "@empty.md")...); code != 2 || len(sent) != 0 || !strings.Contains(errOut, "empty.md is empty") || strings.Contains(errOut, hint) {
			t.Errorf("%s with an empty file: exit %d, sent %v: %s", name, code, sent, errOut)
		}
	}

	// Every other text flag takes @ for a file, as before.
	for _, args := range [][]string{{"comms", "resolve", testTurn, "--decision"}, {"delegate", "--to", "beta-bot", "--text"}, {"notify", "--title", "Hi", "--body"}} {
		sent = nil
		if code, errOut := run("", append(args, "@example-bot hello", "--turn", testTurn)...); code != 2 || len(sent) != 0 || strings.Contains(errOut, hint) {
			t.Errorf("%v: exit %d, sent %v: %s", args, code, sent, errOut)
		}
	}
}
