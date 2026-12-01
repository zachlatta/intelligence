package hostclient

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"
)

func TestParseHeaderWipe(t *testing.T) {
	if _, err := ParseCommand(DevboxHeaderWipeKind, nil); err != nil {
		t.Errorf("no args: %v", err)
	}
	if _, err := ParseCommand(DevboxHeaderWipeKind, []byte(`{"device":"/dev/sda"}`)); err == nil {
		t.Error("a header wipe took a device")
	}
}

// Only a devbox wipes its disk on command: a host without HeaderWipe (every host that did not
// come from devbox provisioning) refuses, before it even needs its Paseo daemon.
func TestExecuteHeaderWipeOnlyOnADevbox(t *testing.T) {
	cmd := Command{ID: "c1", Kind: DevboxHeaderWipeKind}
	w := &Watcher{}
	if _, err := w.Execute(context.Background(), cmd); err == nil || !strings.Contains(err.Error(), "not a devbox") {
		t.Errorf("plain host: err = %v", err)
	}
	calls := 0
	w.HeaderWipe = func(context.Context) error { calls++; return nil }
	if _, err := w.Execute(context.Background(), cmd); err != nil || calls != 1 {
		t.Errorf("devbox: err = %v, calls = %d", err, calls)
	}
	w.HeaderWipe = func(context.Context) error { return errors.New("no LUKS device under /") }
	if _, err := w.Execute(context.Background(), cmd); err == nil || !strings.Contains(err.Error(), "no LUKS device") {
		t.Errorf("failing wipe: err = %v", err)
	}
}

func TestLiveHeaderWipeRunsDevboxWipeWithSudo(t *testing.T) {
	var got []string
	run := func(_ context.Context, name string, args ...string) ([]byte, error) {
		got = append([]string{name}, args...)
		return []byte(`{"ok":true,"action":"header"}` + "\n"), nil
	}
	if err := liveHeaderWipe(context.Background(), run); err != nil {
		t.Fatal(err)
	}
	if want := []string{"sudo", "-n", "/usr/local/sbin/devbox-wipe", "header", "--live"}; !slices.Equal(got, want) {
		t.Errorf("ran %q, want %q", got, want)
	}
	run = func(context.Context, string, ...string) ([]byte, error) {
		return []byte("devbox-wipe: no LUKS device under /\n"), errors.New("exit status 1")
	}
	if err := liveHeaderWipe(context.Background(), run); err == nil || !strings.Contains(err.Error(), "no LUKS device under /") {
		t.Errorf("err = %v", err)
	}
}
