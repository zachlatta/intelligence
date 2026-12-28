package runner

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"time"
)

// This pin is provisioned independently at each end. No field of a
// repository's queue file can supply one.
type TrainTarget struct {
	Account      int64  `json:"account"`
	GitHubRepoID int64  `json:"githubRepoId"`
	Repo         string `json:"repo"`
	Host         string `json:"host"`
	Branch       string `json:"branch"`
	Lane         string `json:"lane"`
	Version      string `json:"version"`
	Authority    string `json:"authority"`
	PolicyDigest string `json:"policyDigest"`
}

var trainRepoName = regexp.MustCompile(`^github\.com/[a-z0-9][a-z0-9-]{0,38}/[a-z0-9_][a-z0-9_.-]{0,99}$`)
var trainName = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.-]{0,127}$`)
var trainHash = regexp.MustCompile(`^[a-f0-9]{64}$`)

func (b TrainTarget) Valid() bool {
	return b.Account > 0 && b.GitHubRepoID > 0 && trainRepoName.MatchString(b.Repo) &&
		!strings.HasSuffix(b.Repo, ".git") && !strings.HasSuffix(b.Repo, ".") &&
		trainName.MatchString(b.Host) && trainName.MatchString(b.Authority) && trainName.MatchString(b.Version) &&
		trainName.MatchString(b.Lane) && trainName.MatchString(b.Branch) && ValidBranch(b.Branch) && trainHash.MatchString(b.PolicyDigest)
}

func TrainDigest(v any) string {
	b, err := json.Marshal(v)
	if err != nil {
		return ""
	}
	return fmt.Sprintf("%x", sha256.Sum256(b))
}

type TrainGrant struct {
	Target    TrainTarget `json:"target"`
	CommandID string      `json:"commandId"`
	Digest    string      `json:"digest"`
	TrainID   string      `json:"trainId"`
	Epoch     string      `json:"epoch"`
	Lease     string      `json:"lease"`
	Base      string      `json:"base"`
	Tip       string      `json:"tip"`
	Expires   time.Time   `json:"expires"`
}

// TrainRelay is where a host sends the one push it was granted: the server's own Git address for that
// push command. The server hands it to the secret broker, which alone can write to the repository. A host
// gets no login of the repository, for this or for anything else.
type TrainRelay struct {
	URL string                                // https://<server>/api/queue/releases/<command>/git
	Key func(context.Context) (string, error) // the host's own key to the server
}

// ReleaseGrantHeader carries a push's grant, as the server signed it, on the host's requests to the relay.
const ReleaseGrantHeader = "X-Intelligence-Release"

// TrainIsolation runs a release's checks. It must end what they started before it returns. How far the
// checks can reach is the implementation's: PlainTrainChecks has no wall around them.
// When before is set, Run must call it after acquiring capacity, immediately before
// starting the command. A refusal must be returned without running the command.
type TrainIsolation interface {
	Run(ctx context.Context, before func(context.Context) error, dir string, env []string, check GateCheck) (GateOutcome, error)
}

var ErrTrainMismatch = errors.New("release evidence disagrees with the pinned range")
