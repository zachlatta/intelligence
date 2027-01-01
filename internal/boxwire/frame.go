// Package boxwire defines the versioned terminal protocol used on the
// dedicated display sockets. Host control messages never carry PTY data.
package boxwire

import (
	"encoding/binary"
	"errors"
	"io"
	"time"
)

const (
	Version = 1
	Max     = 32 << 10
)
const (
	Open byte = iota + 1
	Input
	Output
	Stderr
	Resize
	EOF
	Exit
	Detach
	Ping
)

type Request struct {
	ID     string
	Resume bool
	Args   []string
}
type Report struct {
	ID, Phase, Manifest, Inspection string
	Generation                      int
	Active                          bool
}

type Assignment struct {
	RunID                                                   string
	CPUs                                                    float64
	MemoryMB                                                int
	Fresh                                                   bool
	Placed                                                  time.Time
	ID, Session, Repo, Branch, Host, Phase, Image, Manifest string
	Generation                                              int
	Providers                                               []string
}

type Control struct {
	Assignment
	Token    string
	Terminal Request
}

func Frame(kind byte, data []byte) []byte { return append([]byte{Version, kind}, data...) }
func Number(kind byte, n int) []byte {
	return binary.BigEndian.AppendUint32(Frame(kind, nil), uint32(n))
}
func Code(p []byte) int { return int(binary.BigEndian.Uint32(p[2:])) }
func Valid(p []byte) bool {
	if len(p) < 2 || len(p) > Max+2 || p[0] != Version {
		return false
	}
	switch p[1] {
	case Open, Input, Output, Stderr:
		return len(p) > 2
	case Resize, Exit:
		return len(p) == 6
	case EOF, Detach, Ping:
		return len(p) == 2
	}
	return false
}

var ErrFrame = errors.New("invalid box frame")

func Write(w io.Writer, p []byte) error {
	if !Valid(p) {
		return ErrFrame
	}
	_, err := w.Write(append(binary.BigEndian.AppendUint16(nil, uint16(len(p))), p...))
	return err
}
func Read(r io.Reader) ([]byte, error) {
	var n [2]byte
	if _, err := io.ReadFull(r, n[:]); err != nil {
		return nil, err
	}
	size := int(binary.BigEndian.Uint16(n[:]))
	if size > Max+2 {
		return nil, ErrFrame
	}
	p := make([]byte, size)
	if _, err := io.ReadFull(r, p); err != nil {
		return nil, err
	}
	if !Valid(p) {
		return nil, ErrFrame
	}
	return p, nil
}
