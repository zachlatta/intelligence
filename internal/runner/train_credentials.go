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

// The issuer gives the login for one push. Reading the repository needs none.
// The issuer must return a single-repository credential owned by the
// caller. It must never be a workflow run's credential.
type TrainCredentials interface {
	Push(context.Context, TrainGrant) (*TrainSecret, error)
}

type TrainSecret struct {
	Target   TrainTarget
	Identity string
	Scope    string
	Expires  time.Time
	Token    []byte
}

func (TrainSecret) MarshalJSON() ([]byte, error) {
	return nil, errors.New("release credentials cannot be serialized")
}

func (s *TrainSecret) Close() {
	if s != nil {
		clear(s.Token)
		s.Token = nil
	}
}

func (s *TrainSecret) valid(t TrainTarget, name, scope string) bool {
	return s != nil && s.Target == t && s.Identity == name && s.Scope == scope &&
		time.Now().Before(s.Expires) && time.Until(s.Expires) <= 15*time.Minute &&
		len(s.Token) > 0 && len(s.Token) <= 4096 && !strings.ContainsAny(string(s.Token), "\r\n\x00 ")
}

// A real implementation must isolate processes, credentials, mounts and
// network, and terminate descendants before it returns.
type TrainIsolation interface {
	Run(context.Context, string, []string, GateCheck) (GateOutcome, error)
}

var ErrTrainMismatch = errors.New("release evidence disagrees with the pinned range")
