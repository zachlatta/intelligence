package hostclient

import (
	"bufio"
	"bytes"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/netip"
	"os"
	"path/filepath"
	"strconv"
	"strings"
)

// PeerAgent says which Paseo agent a request to a loopback server on this host came from, by asking
// the kernel rather than the caller: whose socket it is, which processes hold it, and which agent's
// process they descend from. So no agent needs a secret of its own, which its env, Paseo's files and
// its transcript would all show.
//
// Paseo starts each agent as a descendant of its daemon with PASEO_AGENT_ID in its environment, and
// what the agent runs inherits it. A command can start another with a different PASEO_AGENT_ID, so
// every process from the caller up to the daemon must name the same agent, and one that left the
// daemon's tree (a detached process, a Paseo terminal) is no agent's.
//
// It tells apart agents that act as themselves. It is no wall between them: agents on a Paseo host
// run as one user, who can also read the host's key and its own pdw login (README, Bots).
type PeerAgent struct {
	Daemon func() (int, error) // the Paseo daemon's process (paseo.DaemonPID)
	Proc   string              // default /proc
}

// ErrForeignPeer is a request from another user's process, or one that is not this host's.
var ErrForeignPeer = errors.New("not a process of this host's user")

const agentIDEnv = "PASEO_AGENT_ID"

// whyNoDaemon is Agent's one reason for no agent that passes: the daemon is starting again.
const whyNoDaemon = "the Paseo daemon was not found"

func (p *PeerAgent) proc() string {
	if p.Proc != "" {
		return p.Proc
	}
	return "/proc"
}

// Agent is the agent r came from, "" for a process that is no agent's (why says so). Only
// ErrForeignPeer and a host whose kernel cannot say are errors.
func (p *PeerAgent) Agent(r *http.Request) (agent, why string, err error) {
	local, ok := r.Context().Value(http.LocalAddrContextKey).(net.Addr)
	if !ok {
		return "", "", errors.New("the request has no local address")
	}
	inode, uid, err := p.socket(r.RemoteAddr, local.String())
	if err != nil {
		return "", "", err
	}
	if uid != os.Getuid() {
		return "", "", ErrForeignPeer
	}
	daemon, err := p.Daemon()
	if err != nil {
		return "", whyNoDaemon, nil //nolint:nilerr // no daemon, so no agent
	}
	holders := p.holders(inode)
	if len(holders) == 0 {
		return "", "its process has ended, or hides its files", nil
	}
	for _, pid := range holders {
		a, why := p.agentOf(pid, daemon)
		if a == "" {
			return "", why, nil
		}
		if agent != "" && a != agent {
			return "", "its connection is shared by two agents", nil
		}
		agent = a
	}
	return agent, "", nil
}

// socket is the inode and owner of the client's end of the connection client -> server.
func (p *PeerAgent) socket(client, server string) (inode string, uid int, err error) {
	c, err1 := netip.ParseAddrPort(client)
	s, err2 := netip.ParseAddrPort(server)
	if err := errors.Join(err1, err2); err != nil {
		return "", 0, err
	}
	c, s = netip.AddrPortFrom(c.Addr().Unmap(), c.Port()), netip.AddrPortFrom(s.Addr().Unmap(), s.Port())
	for _, name := range []string{"tcp", "tcp6"} {
		f, err := os.Open(filepath.Join(p.proc(), "net", name))
		if err != nil {
			if name == "tcp" {
				return "", 0, fmt.Errorf("this host's kernel does not list its connections: %w", err)
			}
			continue
		}
		sc := bufio.NewScanner(f)
		for sc.Scan() {
			// sl local_address rem_address st tx:rx tr:when retrnsmt uid timeout inode ...
			fs := strings.Fields(sc.Text())
			if len(fs) < 10 {
				continue
			}
			if l, ok := procAddr(fs[1]); !ok || l != c {
				continue
			}
			if rem, ok := procAddr(fs[2]); !ok || rem != s {
				continue
			}
			uid, err := strconv.Atoi(fs[7])
			if err != nil || fs[9] == "0" { // closed already
				continue
			}
			_ = f.Close()
			return fs[9], uid, nil
		}
		_ = f.Close()
	}
	return "", 0, ErrForeignPeer
}

// procAddr reads an address of /proc/net/tcp: 32-bit words in the host's byte order, then the port.
func procAddr(s string) (netip.AddrPort, bool) {
	host, port, ok := strings.Cut(s, ":")
	b, err := hex.DecodeString(host)
	n, perr := strconv.ParseUint(port, 16, 16)
	if !ok || err != nil || perr != nil || (len(b) != 4 && len(b) != 16) {
		return netip.AddrPort{}, false
	}
	for i := 0; i < len(b); i += 4 {
		binary.NativeEndian.PutUint32(b[i:], binary.BigEndian.Uint32(b[i:]))
	}
	a, ok := netip.AddrFromSlice(b)
	return netip.AddrPortFrom(a.Unmap(), uint16(n)), ok
}

// holders are the processes with the socket open, of those this user may look into.
func (p *PeerAgent) holders(inode string) []int {
	want := "socket:[" + inode + "]"
	var out []int
	es, _ := os.ReadDir(p.proc())
	for _, e := range es {
		pid, err := strconv.Atoi(e.Name())
		if err != nil {
			continue
		}
		dir := filepath.Join(p.proc(), e.Name(), "fd")
		fds, err := os.ReadDir(dir)
		if err != nil {
			continue // another user's, or gone
		}
		for _, fd := range fds {
			if to, err := os.Readlink(filepath.Join(dir, fd.Name())); err == nil && to == want {
				out = append(out, pid)
				break
			}
		}
	}
	return out
}

// agentOf is the one agent named from pid up to daemon, or "" and why there is none.
func (p *PeerAgent) agentOf(pid, daemon int) (agent, why string) {
	for range 256 {
		if pid == daemon {
			if agent == "" {
				return "", "it is no agent's process"
			}
			return agent, ""
		}
		if pid <= 1 {
			break
		}
		dir := filepath.Join(p.proc(), strconv.Itoa(pid))
		env, err := os.ReadFile(filepath.Join(dir, "environ"))
		if err != nil {
			break
		}
		for _, kv := range bytes.Split(env, []byte{0}) {
			id, ok := bytes.CutPrefix(kv, []byte(agentIDEnv+"="))
			if !ok || len(id) == 0 {
				continue
			}
			if agent != "" && string(id) != agent {
				return "", "its processes name two agents"
			}
			agent = string(id)
		}
		parent, ok := p.parent(dir)
		if !ok {
			break
		}
		pid = parent
	}
	return "", "it is outside the Paseo daemon's processes"
}

func (p *PeerAgent) parent(dir string) (int, bool) {
	b, err := os.ReadFile(filepath.Join(dir, "stat"))
	if err != nil {
		return 0, false
	}
	// pid (name) state ppid ...: the name may hold anything, so read from the last ')'
	fs := strings.Fields(string(b[bytes.LastIndexByte(b, ')')+1:]))
	if len(fs) < 2 {
		return 0, false
	}
	n, err := strconv.Atoi(fs[1])
	return n, err == nil
}
