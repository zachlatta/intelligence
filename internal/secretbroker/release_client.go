package secretbroker

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"slices"

	"github.com/zachlatta/intelligence/internal/hostclient"
)

// The server's side of releases over the broker's socket. What it signed goes in ReleaseGrantHeader. A
// broker from before the release engine has no such routes: it answers as one with no release App.

func (c *Client) ReleaseCheck(ctx context.Context, s SignedReleaseCheck) (ReleaseAppCheck, error) {
	var out ReleaseAppCheck
	if found, err := c.release(ctx, "check", s, nil, &out); err != nil {
		return ReleaseAppCheck{}, err
	} else if !found {
		return ReleaseAppCheck{Code: codeNotConfigured, Reason: releaseReasons[codeNotConfigured]}, nil
	}
	return out, nil
}

func (c *Client) ReleaseBranch(ctx context.Context, s SignedReleaseQuery) (ReleaseBranch, error) {
	var out ReleaseBranch
	if found, err := c.release(ctx, "branch", s, nil, &out); err != nil {
		return ReleaseBranch{}, err
	} else if !found {
		return branchRefusal(codeNotConfigured), nil
	}
	return out, nil
}

// ReleasePush is ReleaseEngine.Push over the socket; body is a git-receive-pack request. With an error
// the push may still have happened: the result is unknown then, never refused.
func (c *Client) ReleasePush(ctx context.Context, s hostclient.SignedTrainGrant, body io.Reader) (ReleaseResult, error) {
	var out ReleaseResult
	found, err := c.release(ctx, "push", s, body, &out)
	if err == nil && !found {
		return releaseRefusal(codeNotConfigured), nil
	}
	if err == nil && !slices.Contains([]string{ReleaseSent, ReleaseRefused, ReleaseUnknown}, out.Outcome) {
		err = errors.New("secret broker: a push answer without an outcome")
	}
	if err != nil {
		return ReleaseResult{Outcome: ReleaseUnknown, Code: codeUnknown, Reason: releaseReasons[codeUnknown]}, err
	}
	return out, nil
}

func (c *Client) release(ctx context.Context, route string, signed any, body io.Reader, out any) (found bool, err error) {
	raw, err := json.Marshal(signed)
	if err != nil {
		return false, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, "http://secret-broker/v1/release/"+route, body)
	if err != nil {
		return false, err
	}
	req.GetBody = nil // a push is never sent twice
	req.Header.Set(ReleaseGrantHeader, base64.StdEncoding.EncodeToString(raw))
	resp, err := c.http.Do(req)
	if err != nil {
		return false, fmt.Errorf("secret broker: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()
	switch resp.StatusCode {
	case http.StatusOK, http.StatusForbidden: // a refused push is 403, with its reason
	case http.StatusNotFound:
		return false, nil
	default:
		return false, fmt.Errorf("secret broker: release %s: status %d", route, resp.StatusCode)
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(out); err != nil {
		return false, fmt.Errorf("secret broker: release %s: its answer is not readable", route)
	}
	return true, nil
}
