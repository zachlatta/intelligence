package hostclient

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"maps"
	"os"
	"slices"
)

// freshAgents is what FreshAgentsFile holds. The host client starts again at every update of the server, many
// times on a busy day. Without this it would not know which warm Antigravity agents hold the current login, and
// the next message of each chat would wait for a reload that nothing needs.
type freshAgents struct {
	Lease  string   `json:"lease"`  // antigravityLeaseSum of the login files that the agents hold
	Agents []string `json:"agents"` // started or reloaded since those files came
}

// antigravityLeaseSum is a checksum of dir's Antigravity login files, "" when it has none.
func antigravityLeaseSum(dir string) string {
	if dir == "" {
		return ""
	}
	files := readAntigravityLeaseFiles(dir)
	if len(files) == 0 {
		return ""
	}
	h := sha256.New()
	for _, name := range slices.Sorted(maps.Keys(files)) {
		_, _ = fmt.Fprintf(h, "%q %d ", name, len(files[name]))
		_, _ = h.Write(files[name])
	}
	return hex.EncodeToString(h.Sum(nil))
}

// readFreshAgents is the agents that file says hold the login files lease is the checksum of: none when it is
// missing, unreadable or of other files.
func readFreshAgents(file, lease string) []string {
	if file == "" || lease == "" {
		return nil
	}
	b, err := os.ReadFile(file)
	if err != nil {
		return nil
	}
	var f freshAgents
	if json.Unmarshal(b, &f) != nil || f.Lease != lease {
		return nil
	}
	return f.Agents
}

// saveFreshAgents writes which agents hold the login as it is now. A failure only costs the reloads that the
// file saves.
func (w *Watcher) saveFreshAgents() {
	if w.FreshAgentsFile == "" {
		return
	}
	w.agySaving.Lock()
	defer w.agySaving.Unlock()
	w.mu.Lock()
	f := freshAgents{Lease: w.agyLease, Agents: []string{}}
	for id, gen := range w.agyAgentGen {
		if gen == w.agyLeaseGen {
			f.Agents = append(f.Agents, id)
		}
	}
	w.mu.Unlock()
	if f.Lease == "" {
		return
	}
	slices.Sort(f.Agents)
	b, err := json.Marshal(f)
	if err == nil {
		err = writeFileAtomic(w.FreshAgentsFile, b, 0o600, 0o700)
	}
	if err != nil {
		w.log("which agents hold the current login: %v", err)
	}
}

// setAgentFreshLocked records that agent was started or reloaded at rotation count gen. Called with w.mu held.
func (w *Watcher) setAgentFreshLocked(agent string, gen uint64) {
	if w.agyAgentGen == nil {
		w.agyAgentGen = map[string]uint64{}
	}
	w.agyAgentGen[agent] = max(w.agyAgentGen[agent], gen)
}
