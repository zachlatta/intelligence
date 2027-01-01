//go:build linux

package runner

import (
	"context"
	"errors"
	"io"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"
)

// preparePersonal configures the private relay before any clone. On resume
// the workspace, including a modified checkout, belongs to the person.
func (c *Config) preparePersonal(ctx context.Context) (string, error) {
	home := c.home()
	for _, d := range []string{home, filepath.Join(c.Work, GoTmpDir)} {
		if err := os.MkdirAll(d, 0700); err != nil {
			return "", err
		}
	}
	if err := skipOnboarding(home); err != nil {
		return "", err
	}
	env := withEnv(c.environ(), "HOME="+home, "GIT_TERMINAL_PROMPT=0")
	for _, setting := range [][2]string{
		{"url.http://" + c.relay + "/git/.insteadOf", "https://github.com/"},
		{"credential.helper", ""}, {"user.name", c.GitName}, {"user.email", c.GitEmail},
	} {
		if _, err := git(ctx, env, home, "config", "--global", "--replace-all", setting[0], setting[1]); err != nil {
			return "", err
		}
	}
	if c.Repo == "" {
		return home, nil
	}
	u, name, err := CloneURL(c.Repo)
	if err != nil || !strings.HasPrefix(u, "https://github.com/") || name == "home" || name == ".paseo" {
		return "", errors.New("invalid repository")
	}
	dir := filepath.Join(c.Work, name)
	if _, err := os.Lstat(dir); err == nil {
		return dir, nil
	} else if !os.IsNotExist(err) {
		return "", err
	}
	temp, err := os.MkdirTemp(c.Work, ".clone-")
	if err != nil {
		return "", err
	}
	defer os.RemoveAll(temp)
	args := []string{"clone"}
	if c.Base != "" {
		args = append(args, "--branch", c.Base)
	}
	if _, err := git(ctx, env, home, append(args, "--", u, temp)...); err != nil {
		return "", err
	}
	return dir, os.Rename(temp, dir)
}

// runPersonal uses the workflow daemon supervisor and the same runtime
// wrapper. Only this loopback listener talks to the host's token relay.
func runPersonal(ctx context.Context, c *Config) error {
	if err := keepMemoryPrivate(); err != nil {
		return err
	}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	listener, err := net.Listen("tcp", "127.0.0.1:27842")
	if err != nil {
		return err
	}
	defer listener.Close()
	c.relay = listener.Addr().String()
	go func() {
		for {
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			go forwardBox(ctx, conn, filepath.Join(c.IO, "relay.sock"))
		}
	}()
	dir, err := c.preparePersonal(ctx)
	if err != nil {
		return err
	}
	home := filepath.Join(c.Work, ".paseo")
	if err := os.MkdirAll(home, 0700); err != nil {
		return err
	}
	if err := writeClaudeModels(c.IO, home); err != nil {
		return err
	}
	env := slices.DeleteFunc(c.paseoEnv(), func(kv string) bool { return strings.HasPrefix(kv, EnvRunID+"=") })
	env = withEnv(env, "PASEO_HOME="+home, "TERM=xterm-256color")
	if err := c.servePaseo(ctx, home, env); err != nil {
		return err
	}
	defer func() {
		stop, done := context.WithTimeout(context.Background(), 15*time.Second)
		defer done()
		_ = c.stopPaseo(stop, home, env)
	}()
	if err := bridge(ctx, filepath.Join(c.IO, PaseoSockName), func() (string, string, error) { return paseoUpstream(home) }); err != nil {
		return err
	}
	pool := terminalPool{daemonHome: home, ctx: ctx, dir: dir, env: env, wrapper: c.RuntimeEnv}
	l, err := net.Listen("unix", filepath.Join(c.IO, "display.sock"))
	if err != nil {
		return err
	}
	defer l.Close()
	go func() {
		for {
			conn, err := l.Accept()
			if err != nil {
				return
			}
			go pool.serve(conn)
		}
	}()
	go func() {
		t := time.NewTicker(2 * time.Second)
		defer t.Stop()
		for {
			busy := "idle"
			if pool.busy() {
				busy = "busy"
			}
			_ = writeFileAtomic(filepath.Join(c.IO, "activity"), []byte(busy), 0600)
			select {
			case <-ctx.Done():
				return
			case <-t.C:
			}
		}
	}()
	st := Status{Phase: PhaseReady, Repo: dir}
	c.report(st)
	c.keepPaseo(ctx, home, env, &st)
	<-ctx.Done()
	return nil
}

func forwardBox(ctx context.Context, c net.Conn, path string) {
	defer c.Close()
	var d net.Dialer
	up, err := d.DialContext(ctx, "unix", path)
	if err != nil {
		return
	}
	defer up.Close()
	go func() { _, _ = io.Copy(up, c); _ = up.Close() }()
	_, _ = io.Copy(c, up)
}
