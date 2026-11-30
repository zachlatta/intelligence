package fleet

import (
	"bytes"
	"errors"
	"testing"

	"github.com/zachlatta/intelligence/internal/hostclient"
)

func TestRefuseOversizedArgsOnlyWhenTheFrameMustOverflow(t *testing.T) {
	t.Parallel()
	text := func(body []byte) []byte {
		return append(append([]byte(`{"agentId":"a1","text":"`), body...), `"}`...)
	}
	over := bytes.Repeat([]byte("x"), hostclient.MaxFrame)
	var bad *BadCommandError
	if err := refuseOversizedArgs(text(over)); !errors.As(err, &bad) {
		t.Fatalf("oversized args = %v, want BadCommandError", err)
	}
	for name, args := range map[string][]byte{
		"small":              text([]byte("hi")),
		"compacts under max": append(bytes.Repeat([]byte(" "), hostclient.MaxFrame), text([]byte("hi"))...),
		"escapes":            text(append(bytes.Repeat([]byte("x"), hostclient.MaxFrame), `\n`...)),
		"attachment ref":     text(append(bytes.Repeat([]byte("x"), hostclient.MaxFrame), "[attachment:"...)),
	} {
		if err := refuseOversizedArgs(args); err != nil {
			t.Errorf("%s: refused early: %v", name, err)
		}
	}
}
