package runner

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/zachlatta/intelligence/internal/boxwire"
	"github.com/zachlatta/intelligence/internal/gatewayrelay"
	"github.com/zachlatta/intelligence/internal/paseo"
)

// BoxHost uses the Manager's identity locks, network, image, credential
// renewals and container builder. Workflow recovery never scans its mounts.
type BoxHost struct {
	m    *Manager
	mu   sync.Mutex
	live map[string]*boxInstance
}
type boxInstance struct {
	r     *run
	relay *http.Server
}

func (m *Manager) Boxes() *BoxHost {
	return &BoxHost{m: m, live: make(map[string]*boxInstance)}
}

func (h *BoxHost) instance(id string) *boxInstance {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.live[id]
}

func (h *BoxHost) Close() {
	h.mu.Lock()
	defer h.mu.Unlock()
	for id, p := range h.live {
		_ = p.relay.Close()
		delete(h.live, id)
	}
}

func (h *BoxHost) root(id string) string {
	return filepath.Join(h.m.cfg.StateDir, "boxes", id)
}

func validBoxOwner(a boxwire.Assignment) bool {
	if a.RunID != "" {
		return a.Session == "" && runIDRE.MatchString(a.RunID) && a.CPUs > 0 && a.MemoryMB > 0
	}
	return runIDRE.MatchString(a.Session)
}

func (p *boxInstance) matches(a boxwire.Assignment) bool {
	st := &p.r.st
	return st.Generation == a.Generation && st.personal == a.Session && st.boxRun == a.RunID
}

// Start is also recovery after a host update. The current epoch must mint
// successfully before touching any guest state. Never recreate a lost disk.
func (h *BoxHost) Start(ctx context.Context, a boxwire.Assignment) error {
	if !runIDRE.MatchString(a.ID) || !validBoxOwner(a) || a.Generation < 1 || !imageRE.MatchString(a.Image) {
		return ErrNoRun
	}
	m := h.m
	defer m.lockRun(a.ID)()
	if live := h.instance(a.ID); live != nil {
		if !live.matches(a) {
			return ErrNoRun
		}
		return nil
	}
	name, err := ContainerName(a.ID, a.Generation)
	if err != nil {
		return err
	}
	eng, ok := m.cfg.Engine.(ShellEngine)
	if !ok {
		return ErrNoRun
	}
	running, err := eng.Running(ctx, name)
	if err != nil {
		return err
	}
	if !running {
		if a.Phase != "starting" {
			return ErrNoRun
		}
		if err = eng.EnsureImage(ctx, a.Image); err != nil {
			return err
		}
	}
	root := h.root(a.ID)
	dir := filepath.Join(root, fmt.Sprint(a.Generation))
	r := &run{dir: dir, st: state{personal: a.Session, boxRun: a.RunID, RunID: a.ID, Generation: a.Generation, Container: name, Image: a.Image, Providers: a.Providers,
		Routes: []string{"git", "pdw", "secrets"}, Branch: "main", Base: a.Branch}}
	if a.Repo != "" {
		r.st.Repo = "https://" + a.Repo
	}
	cred, err := m.api.mintRoot(ctx, r.st.owner(), name, a.Generation, a.Image)
	if err != nil {
		return err
	}
	r.setRoot(cred)
	if err = m.renewGateway(ctx, r); err != nil {
		return err
	}
	work := filepath.Join(root, "work")
	if err = os.MkdirAll(root, 0700); err != nil {
		return err
	}
	if err = claimBoxDisk(root, a.Generation); err != nil {
		return err
	}
	if !running && (a.Generation == 1 || a.Fresh) {
		if err = os.MkdirAll(work, 0700); err != nil {
			return err
		}
	}
	if st, err := os.Stat(work); err != nil || !st.IsDir() {
		return errors.New("box storage missing")
	}
	ioDir := filepath.Join(dir, "io")
	if err = os.MkdirAll(ioDir, 0700); err != nil {
		return err
	}
	target, err := url.Parse(m.cfg.GatewayURL)
	if err != nil || target.Host == "" {
		return errors.New("missing gateway")
	}
	sock := filepath.Join(ioDir, "relay.sock")
	_ = os.Remove(sock)
	l, err := net.Listen("unix", sock)
	if err != nil {
		return err
	}
	relay := &gatewayrelay.Relay{Gateway: target, Proxy: m.cfg.GatewayProxy, Token: func(context.Context) (string, error) {
		g := r.boxGateway.Load()
		if g == nil || !m.now().Before(g.ExpiresAt) {
			return "", errNoGatewayToken
		}
		return g.Token, nil
	}, Logf: func(string, ...any) {}}
	server := &http.Server{Handler: relay, ReadHeaderTimeout: 15 * time.Second}
	go func() { _ = server.Serve(l) }()
	success := false
	defer func() {
		if !success {
			_ = server.Close()
		}
	}()
	if !running {
		env := m.runnerEnv(r.st)
		env[EnvPDW] = "on"
		cpus, memory := 2.0, 4096
		if a.RunID != "" {
			cpus, memory = a.CPUs, a.MemoryMB
		}
		cs, err := m.containerSpec(r, env, 365*24*time.Hour, cpus, memory, 0)
		if err != nil {
			return err
		}
		cs.Mounts[0].Source = work
		cs.Cmd = []string{"runner", "box"}
		if _, err = m.cfg.Network.Create(ctx, a.ID, m.cfg.Policy); err != nil {
			return err
		}
		if err = eng.Run(ctx, cs); err != nil {
			return err
		}
	}
	h.mu.Lock()
	h.live[a.ID] = &boxInstance{r, server}
	h.mu.Unlock()
	success = true
	return nil
}

// The host owns the parent directory. Neither bind mount includes it.
func claimBoxDisk(root string, generation int) error {
	if _, err := os.Lstat(filepath.Join(root, "discard")); !os.IsNotExist(err) {
		return ErrNoRun
	}
	path := filepath.Join(root, "generation")
	b, err := os.ReadFile(path)
	if err == nil {
		previous, err := strconv.Atoi(string(b))
		if err != nil || previous > generation {
			return ErrNoRun
		}
	} else if !os.IsNotExist(err) {
		return err
	}
	return writeFileAtomic(path, []byte(strconv.Itoa(generation)), 0600)
}

func (h *BoxHost) Stop(ctx context.Context, a boxwire.Assignment) (string, error) {
	if !runIDRE.MatchString(a.ID) || a.Generation < 1 {
		return "", ErrNoRun
	}
	m := h.m
	defer m.lockRun(a.ID)()
	name, err := ContainerName(a.ID, a.Generation)
	if err != nil {
		return "", err
	}
	root := h.root(a.ID)
	p := h.instance(a.ID)
	if p != nil && (p.r.st.Generation != a.Generation || p.r.st.boxRun != a.RunID) {
		return "", ErrNoRun
	}
	if err := os.MkdirAll(root, 0700); err != nil {
		return "", err
	}
	if err := claimBoxDisk(root, a.Generation); err != nil {
		return "", err
	}
	if a.Fresh {
		if err := os.MkdirAll(filepath.Join(root, "work"), 0700); err != nil {
			return "", err
		}
	}
	if p != nil {
		_ = p.relay.Close()
		h.mu.Lock()
		delete(h.live, a.ID)
		h.mu.Unlock()
	}
	eng, ok := m.cfg.Engine.(ContainerRemover)
	if !ok {
		return "", ErrNoRun
	}
	if err = m.cfg.Engine.Stop(ctx, name, m.cfg.StopGrace); err != nil {
		return "", err
	}
	if err = eng.RemoveContainer(ctx, name); err != nil {
		return "", err
	}
	if err = m.cfg.Network.Remove(ctx, a.ID); err != nil {
		return "", err
	}
	if err := removeRunDir(filepath.Join(root, strconv.Itoa(a.Generation))); err != nil {
		return "", err
	}
	// Compute is stopped even when local storage cannot be read. An empty
	// manifest blocks discard and lets the server report the storage issue.
	manifest, _ := boxManifest(filepath.Join(root, "work"))
	return manifest, nil
}

func (h *BoxHost) remove(a boxwire.Assignment) (string, error) {
	if !runIDRE.MatchString(a.ID) || a.Generation < 1 || a.Manifest == "" {
		return "", ErrNoRun
	}
	defer h.m.lockRun(a.ID)()
	if h.instance(a.ID) != nil {
		return "", ErrNoRun
	}
	root := h.root(a.ID)
	generation, err := os.ReadFile(filepath.Join(root, "generation"))
	if err != nil || string(generation) != strconv.Itoa(a.Generation) {
		return "", ErrNoRun
	}
	work := filepath.Join(root, "work")
	receipt := filepath.Join(root, "discard")
	trash := filepath.Join(root, "discarding")
	finish := func() (string, error) {
		entries, err := os.ReadDir(root)
		if err != nil {
			return "", err
		}
		for _, entry := range entries {
			if _, err := strconv.Atoi(entry.Name()); err == nil && entry.IsDir() {
				if err := removeRunDir(filepath.Join(root, entry.Name())); err != nil {
					return "", err
				}
			}
		}
		return a.Manifest, removeRunDir(trash)
	}
	if _, err := os.Lstat(work); os.IsNotExist(err) {
		b, err := os.ReadFile(receipt)
		if err != nil || string(b) != a.Manifest {
			return "", ErrNoRun
		}
		return finish()
	}
	hash, err := boxManifest(work)
	if err != nil {
		return "", err
	}
	if hash != a.Manifest {
		return hash, nil
	}
	if err := writeFileAtomic(receipt, []byte(hash), 0600); err != nil {
		return "", err
	}
	if err := os.Rename(work, trash); err != nil {
		return "", err
	}
	return finish()
}

func (p *boxInstance) busy(ctx context.Context) bool {
	dir := filepath.Join(p.r.dir, "io")
	f, err := openGuest(dir, "activity")
	if err != nil {
		return true
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil || time.Since(st.ModTime()) > 10*time.Second {
		return true
	}
	report, err := readBounded(f, "activity", 64<<10)
	if err != nil || string(report) == "busy" {
		return true
	}
	c, err := dialBoxPaseo(ctx, dir)
	if err != nil {
		return true
	}
	defer c.Close()
	agents, err := c.Agents(ctx)
	if err != nil {
		return true
	}
	return boxAgentsBusy(string(report), agents)
}

// A provider can outlive a turn. The guest identifies the processes, but
// only the daemon can confirm the matching agents have finished their work.
func boxAgentsBusy(report string, agents []paseo.Agent) bool {
	var providers map[string]string
	if report != "idle" && (json.Unmarshal([]byte(report), &providers) != nil || len(providers) == 0) {
		return true
	}
	for _, a := range agents {
		if a.WaitCount() > 0 || len(a.PendingPermissions) > 0 {
			return true
		}
		switch a.Status {
		case "idle", "error":
			if a.ID != "" && a.Provider != "" && providers[a.ID] == a.Provider {
				delete(providers, a.ID)
			}
		case "closed":
		default:
			return true
		}
	}
	return len(providers) != 0
}

func dialBoxPaseo(ctx context.Context, dir string) (*paseo.Client, error) {
	b, err := readGuest(dir, PaseoCredName, 4096)
	if err != nil {
		return nil, err
	}
	path, closeFile, err := guestSocket(filepath.Join(dir, PaseoSockName))
	if err != nil {
		return nil, err
	}
	defer closeFile()
	return paseo.Dial(ctx, paseo.Target{URL: PaseoSockURL, Socket: path, ClientID: "intelligence-box", Token: strings.TrimSpace(string(b))})
}

// Watch announces runner capability only from a configured, connected
// host. The server returns desired state, so a lost response is retried.
func (h *BoxHost) Watch(ctx context.Context) {
	var wg sync.WaitGroup
	defer wg.Wait()
	tick := time.NewTicker(10 * time.Second)
	defer tick.Stop()
	var pending sync.Map
	for {
		var jobs []boxwire.Assignment
		if err := h.m.api.post(ctx, "/api/boxes/sync", "", struct{}{}, &jobs); err == nil {
			for _, job := range jobs {
				if _, busy := pending.LoadOrStore(job.ID, true); busy {
					continue
				}
				wg.Go(func() {
					defer pending.Delete(job.ID)
					h.Reconcile(ctx, job)
				})
			}
		}
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		}
	}
}

func (h *BoxHost) Reconcile(ctx context.Context, a boxwire.Assignment) {
	result := boxwire.Report{ID: a.ID, Generation: a.Generation}
	var err error
	switch a.Phase {
	case "removing":
		result.Manifest, err = h.remove(a)
		if err != nil {
			return
		}
		result.Phase = "deleted"
		if result.Manifest != a.Manifest {
			result.Phase = "stopped"
		}
	case "stopping":
		result.Manifest, err = h.Stop(ctx, a)
		if err != nil {
			return
		}
		result.Phase = "stopped"
		if docker, ok := h.m.cfg.Engine.(Docker); ok && result.Manifest != "" {
			result.Inspection = inspectBoxWork(ctx, docker, filepath.Join(h.root(a.ID), "work"), a.Image)
		}
	case "starting", "running":
		result.Phase = "failed"
		if err = h.Start(ctx, a); err != nil {
			if !boxRefused(err) {
				return
			}
			break
		}
		p := h.instance(a.ID)
		if p == nil {
			return
		}
		r := p.r
		if a.Phase == "starting" {
			probe, cancel := context.WithTimeout(ctx, 5*time.Second)
			err := h.WaitReady(probe, a)
			cancel()
			if err != nil {
				if !boxRefused(err) {
					return
				}
				break
			}
		}
		if ok, err := h.m.cfg.Engine.Running(ctx, r.st.Container); err != nil {
			return
		} else if !ok {
			break
		}
		if err = h.m.renew(ctx, r); err != nil {
			if !boxRefused(err) {
				return
			}
			break
		}
		probe, cancel := context.WithTimeout(ctx, 4*time.Second)
		result.Active = a.RunID == "" && p.busy(probe)
		cancel()
		result.Phase = "running"
	default:
		return
	}
	_ = h.m.api.post(ctx, "/api/boxes/report", "", result, nil)
}

// A failed observation isn't an observation of failure. Only a definitive
// rejection or a confirmed guest exit may end the credential epoch.
func boxRefused(err error) bool {
	if errors.Is(err, ErrNoRun) {
		return true
	}
	var apiErr *APIError
	if errors.As(err, &apiErr) {
		switch apiErr.Status {
		case http.StatusUnauthorized, http.StatusForbidden, http.StatusNotFound, http.StatusConflict, http.StatusGone:
			return true
		}
	}
	return false
}
