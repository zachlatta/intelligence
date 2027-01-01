package boxwire

import (
	"bytes"
	"testing"
)

func TestFrames(t *testing.T) {
	t.Parallel()
	for _, p := range [][]byte{nil, {0, Input}, {Version, Resize, 1}, make([]byte, Max+3), {Version, Exit, 42}} {
		if Valid(p) {
			t.Errorf("bad frame accepted: length %d", len(p))
		}
	}
	var buf bytes.Buffer
	if err := Write(&buf, Frame(Output, []byte("ok"))); err != nil {
		t.Fatal(err)
	}
	p, err := Read(&buf)
	if err != nil || !bytes.Equal(p, []byte{Version, Output, 'o', 'k'}) {
		t.Fatalf("frame %v %v", p, err)
	}
}
