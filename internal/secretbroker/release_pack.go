package secretbroker

import (
	"bytes"
	"compress/zlib"
	"context"
	"crypto/sha1" // Git names objects by it
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/zachlatta/intelligence/internal/runner"
)

// What a push to the release engine holds, read here and not taken from whoever sent it: the ref
// commands (readPush), and the commits of its pack (readPack). A commit's name is worked out from its
// bytes, so that one commit descends from another is proved by the pack itself.

const zeroOID = "0000000000000000000000000000000000000000"

var oidRE = regexp.MustCompile(`^[0-9a-f]{40}$`)

const (
	maxPktLine      = 65520 // Git's own limit, the four bytes of the length included
	maxPackObjects  = 1 << 20
	maxPackInflated = 2 << 30 // all objects together, so a small pack cannot keep the broker busy
	maxCommitSize   = 1 << 20
	maxPackCommits  = 20_000
	maxCommitsKept  = 64 << 20 // the text of all commits, which stays in memory: a few bytes of delta can make a long one
)

var (
	errPushLines = errors.New("not one ref command")
	errPack      = errors.New("not a pack that can be read")
	errReport    = errors.New("not a whole report of one ref")
)

// pktLine reads one pkt-line of b: its text, what is after it, and whether it was a flush.
func pktLine(b []byte) (line, rest []byte, flush bool, err error) {
	if len(b) < 4 {
		return nil, nil, false, errPushLines
	}
	n, err := strconv.ParseUint(string(b[:4]), 16, 16)
	switch {
	case err != nil || n > 0 && n <= 4 || n > maxPktLine || int(n) > len(b):
		return nil, nil, false, errPushLines
	case n == 0:
		return nil, b[4:], true, nil
	}
	return b[4:n], b[n:], false, nil
}

type pushCommand struct{ old, tip, ref string }

// readPush reads a git-receive-pack request: exactly one command, then the pack. Whatever could make
// GitHub read it as something else (shallow lines, push options, a certificate) is refused.
func readPush(body []byte) (pushCommand, []byte, error) {
	line, rest, flush, err := pktLine(body)
	if err != nil || flush {
		return pushCommand{}, nil, errPushLines
	}
	text, caps, ok := strings.Cut(strings.TrimSuffix(string(line), "\n"), "\x00")
	f := strings.Split(text, " ")
	if !ok || len(f) != 3 || !oidRE.MatchString(f[0]) || !oidRE.MatchString(f[1]) {
		return pushCommand{}, nil, errPushLines
	}
	for _, c := range strings.Fields(caps) {
		if !slices.Contains([]string{"report-status", "ofs-delta", "quiet", "object-format=sha1"}, c) && !strings.HasPrefix(c, "agent=") {
			return pushCommand{}, nil, errPushLines
		}
	}
	_, pack, flush, err := pktLine(rest)
	if err != nil || !flush {
		return pushCommand{}, nil, errPushLines
	}
	return pushCommand{f[0], f[1], f[2]}, pack, nil
}

// readReport reads Git's whole answer to a push of the one ref (report-status): whether the ref moved,
// or was refused. Anything but the unpack line, that ref's one line, the flush and the end is an error,
// since what then became of the ref is not known. So is a refusal for a reason that is no decision by
// name (runner.NamedRefusal): one that speaks of a failure, a timeout or where the ref is can stand beside a
// ref that moved.
func readReport(body []byte, ref string) (moved bool, err error) {
	line, rest, flush, err := pktLine(body)
	if err != nil || flush || strings.TrimSuffix(string(line), "\n") != "unpack ok" {
		return false, errReport
	}
	line, rest, flush, err = pktLine(rest)
	if err != nil || flush || string(rest) != "0000" {
		return false, errReport
	}
	text := strings.TrimSuffix(string(line), "\n")
	if text == "ok "+ref {
		return true, nil
	}
	if why, refused := strings.CutPrefix(text, "ng "+ref+" "); !refused || !runner.NamedRefusal(why) || strings.Contains(why, "\n") {
		return false, errReport
	}
	return false, nil
}

// contextReader is r until ctx is over. It does not cut a Read that blocks.
type contextReader struct {
	ctx context.Context
	r   io.Reader
}

func (c contextReader) Read(p []byte) (int, error) {
	if err := c.ctx.Err(); err != nil {
		return 0, err
	}
	return c.r.Read(p)
}

// packCommits is each commit of a pack, and its parents.
type packCommits map[string][]string

// descends says whether tip is in the pack and base is among its ancestors, by a chain of commits
// that are all in the pack.
func (c packCommits) descends(tip, base string) bool {
	seen := map[string]bool{}
	todo := []string{tip}
	for len(todo) > 0 {
		at := todo[len(todo)-1]
		todo = todo[:len(todo)-1]
		if seen[at] {
			continue
		}
		seen[at] = true
		for _, p := range c[at] {
			if p == base {
				return true
			}
			todo = append(todo, p)
		}
	}
	return false
}

func readPack(ctx context.Context, pack []byte) (packCommits, error) {
	return readPackLimited(ctx, pack, maxPackInflated)
}

// readPackLimited reads a whole pack, checks its checksum and returns its commits. It keeps nothing
// of other objects. A commit stored as a delta of one that is not in the pack before it is left out,
// so that whatever needs it is refused: git makes no such pack for ReleaseAdvertisement. It stops when
// ctx is over.
func readPackLimited(ctx context.Context, pack []byte, limit int64) (packCommits, error) {
	if len(pack) < 12+sha1.Size || string(pack[:4]) != "PACK" || binary.BigEndian.Uint32(pack[4:8]) != 2 {
		return nil, errPack
	}
	body, sum := pack[:len(pack)-sha1.Size], pack[len(pack)-sha1.Size:]
	if got := sha1.Sum(body); !bytes.Equal(got[:], sum) {
		return nil, errPack
	}
	count := binary.BigEndian.Uint32(pack[8:12])
	if count == 0 || count > maxPackObjects {
		return nil, errPack
	}
	r := bytes.NewReader(body[12:])
	at := func() int64 { return int64(len(body) - r.Len()) }
	starts := make(map[int64]bool, count)
	byOffset, byName, out := map[int64][]byte{}, map[string][]byte{}, packCommits{}
	var z io.ReadCloser
	kept := 0
	for range count {
		start := at()
		kind, size, err := packHeader(r)
		if err != nil {
			return nil, err
		}
		var from []byte // the commit this is a delta of
		commit := kind == 1
		switch kind {
		case 1, 2, 3, 4:
		case 6:
			back, err := packOffset(r)
			if err != nil || !starts[start-back] {
				return nil, errPack
			}
			from, commit = byOffset[start-back], byOffset[start-back] != nil
		case 7:
			var name [sha1.Size]byte
			if _, err := io.ReadFull(r, name[:]); err != nil {
				return nil, errPack
			}
			from = byName[hex.EncodeToString(name[:])]
			commit = from != nil
		default:
			return nil, errPack
		}
		starts[start] = true
		if limit -= size; limit < 0 || commit && size > maxCommitSize {
			return nil, errPack
		}
		if z == nil {
			z, err = zlib.NewReader(r)
		} else if again, ok := z.(zlib.Resetter); ok {
			err = again.Reset(r, nil)
		} else {
			err = errPack
		}
		if err != nil {
			return nil, errPack
		}
		var data bytes.Buffer
		to := io.Discard
		if commit {
			to = &data
		}
		// One byte more than it said it is shows an object that lies about its size. Reading to the
		// end also checks the object's own checksum.
		if n, err := io.Copy(to, io.LimitReader(contextReader{ctx, z}, size+1)); err != nil || n != size {
			return nil, errPack
		}
		if !commit {
			continue
		}
		text := data.Bytes()
		if from != nil {
			if text, err = applyDelta(from, text); err != nil {
				return nil, err
			}
		}
		if kept += len(text); kept > maxCommitsKept {
			return nil, errPack
		}
		parents, err := commitParents(text)
		if err != nil {
			return nil, err
		}
		h := sha1.New()
		_, _ = fmt.Fprintf(h, "commit %d\x00", len(text))
		_, _ = h.Write(text)
		name := hex.EncodeToString(h.Sum(nil))
		byOffset[start], byName[name], out[name] = text, text, parents
		if len(out) > maxPackCommits {
			return nil, errPack
		}
	}
	if r.Len() != 0 {
		return nil, errPack
	}
	return out, nil
}

func packHeader(r io.ByteReader) (kind byte, size int64, err error) {
	b, err := r.ReadByte()
	if err != nil {
		return 0, 0, errPack
	}
	kind, size = b>>4&7, int64(b&15)
	for shift := 4; b&0x80 != 0; shift += 7 {
		if b, err = r.ReadByte(); err != nil || shift > 39 {
			return 0, 0, errPack
		}
		size |= int64(b&0x7f) << shift
	}
	return kind, size, nil
}

func packOffset(r io.ByteReader) (int64, error) {
	b, err := r.ReadByte()
	if err != nil {
		return 0, errPack
	}
	n := int64(b & 0x7f)
	for b&0x80 != 0 {
		if b, err = r.ReadByte(); err != nil || n > 1<<40 {
			return 0, errPack
		}
		n = (n+1)<<7 | int64(b&0x7f)
	}
	if n == 0 {
		return 0, errPack
	}
	return n, nil
}

// applyDelta is the object that delta makes of base (gitformat-pack, Deltified representation).
func applyDelta(base, delta []byte) ([]byte, error) {
	from, n := binary.Uvarint(delta)
	if n <= 0 || from != uint64(len(base)) {
		return nil, errPack
	}
	delta = delta[n:]
	size, n := binary.Uvarint(delta)
	if n <= 0 || size > maxCommitSize {
		return nil, errPack
	}
	delta = delta[n:]
	out := make([]byte, 0, size)
	for len(delta) > 0 {
		op := delta[0]
		delta = delta[1:]
		var part []byte
		if op&0x80 != 0 { // copy from base: which bytes of the offset and size follow
			var v [7]uint32
			for i := range v {
				if op&(1<<i) == 0 {
					continue
				}
				if len(delta) == 0 {
					return nil, errPack
				}
				v[i], delta = uint32(delta[0]), delta[1:]
			}
			start, length := uint64(v[0]|v[1]<<8|v[2]<<16|v[3]<<24), uint64(v[4]|v[5]<<8|v[6]<<16)
			if length == 0 {
				length = 0x10000
			}
			if start+length > uint64(len(base)) {
				return nil, errPack
			}
			part = base[start : start+length]
		} else {
			if op == 0 || int(op) > len(delta) {
				return nil, errPack
			}
			part, delta = delta[:op], delta[op:]
		}
		if uint64(len(out)+len(part)) > size {
			return nil, errPack
		}
		out = append(out, part...)
	}
	if uint64(len(out)) != size {
		return nil, errPack
	}
	return out, nil
}

// commitParents reads a commit's parents as Git does: the lines right after its tree.
func commitParents(text []byte) ([]string, error) {
	head, rest, ok := strings.Cut(string(text), "\n")
	if tree, is := strings.CutPrefix(head, "tree "); !ok || !is || !oidRE.MatchString(tree) {
		return nil, errPack
	}
	parents := []string{}
	for {
		line, after, ok := strings.Cut(rest, "\n")
		p, is := strings.CutPrefix(line, "parent ")
		if !is {
			return parents, nil
		}
		if !ok || !oidRE.MatchString(p) {
			return nil, errPack
		}
		parents, rest = append(parents, p), after
	}
}
