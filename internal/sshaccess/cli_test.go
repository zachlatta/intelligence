package sshaccess

import (
	"bytes"
	"context"
	"io"
	"strings"
	"testing"
)

func TestCLIRunsTheCommandThroughTheRelayAndExitsWithItsStatus(t *testing.T) {
	t.Parallel()
	var seen string
	gw := fakeGateway(t, false, nil, func(cmd string, stdin io.Reader, stdout, stderr io.Writer) End {
		seen = cmd
		b, _ := io.ReadAll(stdin)
		_, _ = stdout.Write(b)
		return End{Ended: EndExit, ExitStatus: 5}
	})
	defer gw.Close()
	env := map[string]string{EnvSSHURL: gw.URL + "/ssh"}
	var out, errb bytes.Buffer
	code := CLI(context.Background(), []string{"web-1", "--", "ls", "-l", "a b"}, func(k string) string { return env[k] },
		strings.NewReader("in"), &out, &errb)
	if code != 5 || out.String() != "in" || seen != `'ls' '-l' 'a b'` {
		t.Fatalf("code %d stdout %q command %q stderr %q", code, out.String(), seen, errb.String())
	}
	// One argument is a shell command as it is.
	code = CLI(context.Background(), []string{"web-1", "df -h | tail -1"}, func(k string) string { return env[k] }, nil, &out, &errb)
	if code != 5 || seen != "df -h | tail -1" {
		t.Fatalf("code %d command %q", code, seen)
	}
}

func TestCLIExplainsEndsAndRefusals(t *testing.T) {
	t.Parallel()
	gw := fakeGateway(t, false, nil, func(string, io.Reader, io.Writer, io.Writer) End {
		return End{Ended: EndRevoked, ExitStatus: 255, Message: "the SSH grant was revoked"}
	})
	defer gw.Close()
	var errb bytes.Buffer
	env := map[string]string{EnvSSHURL: gw.URL + "/ssh"}
	if code := CLI(context.Background(), []string{"web-1", "uptime"}, func(k string) string { return env[k] }, nil, io.Discard, &errb); code != 255 ||
		!strings.Contains(errb.String(), "revoked") {
		t.Fatalf("code %d stderr %q", code, errb.String())
	}
	refusing := fakeGateway(t, true, nil, nil)
	defer refusing.Close()
	errb.Reset()
	env[EnvSSHURL] = refusing.URL + "/ssh"
	if code := CLI(context.Background(), []string{"web-1", "uptime"}, func(k string) string { return env[k] }, nil, io.Discard, &errb); code != 255 ||
		!strings.Contains(errb.String(), "no live ssh grant") {
		t.Fatalf("code %d stderr %q", code, errb.String())
	}
	// Outside a V2 run container, and with bad arguments.
	errb.Reset()
	if code := CLI(context.Background(), []string{"web-1", "uptime"}, func(string) string { return "" }, nil, io.Discard, &errb); code != 2 ||
		!strings.Contains(errb.String(), "V2 run") {
		t.Fatalf("code %d stderr %q", code, errb.String())
	}
	for _, args := range [][]string{nil, {"web-1"}, {"Bad/Name", "x"}} {
		if code := CLI(context.Background(), args, func(k string) string { return env[k] }, nil, io.Discard, io.Discard); code != 2 {
			t.Fatalf("%q: code %d", args, code)
		}
	}
}
