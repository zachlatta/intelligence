package workflow

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"
	"time"

	"github.com/zachlatta/intelligence/internal/runner"
)

// handOverLimit bounds all of handing over a change, after the ask it goes with was made and answered.
const handOverLimit = 5 * time.Second

// handOverChange uploads the commits of c, the change in dir that run just asked a sign-off for, for the
// merge queue. The ask is made already, and its answer printed: nothing here fails or undoes it. It does
// nothing in a repository whose queue file does not turn the queue on.
func handOverChange(ctx context.Context, server, key, run, dir string, c SignoffChange, api, store *http.Client) error {
	ctx, cancel := context.WithTimeout(ctx, handOverLimit)
	defer cancel()
	top := gitTop(ctx, dir)
	if top == "" || c.Head == "" || c.Base == "" || c.Head == c.Base || runner.WorktreeQueueMode(ctx, os.Environ(), top) == runner.QueueOff {
		return nil
	}
	b, err := runner.ChangeBundle(ctx, os.Environ(), top, c.Base, c.Head, runner.MaxChangeBundle)
	if err != nil {
		return err
	}
	sum := sha256.Sum256(b)
	base := strings.TrimRight(server, "/") + "/api/workflow-runs/" + run + "/change-bundle"
	post := func(url string, in, out any) error {
		body, err := json.Marshal(in)
		if err != nil {
			return err
		}
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(body))
		if err != nil {
			return err
		}
		req.Header.Set("Content-Type", "application/json")
		setHostKey(req, key)
		res, err := api.Do(req)
		if err != nil {
			return err
		}
		defer func() { _ = res.Body.Close() }()
		said, _ := io.ReadAll(io.LimitReader(res.Body, 64<<10))
		if res.StatusCode/100 != 2 {
			return fmt.Errorf("the server answered %s", res.Status)
		}
		return json.Unmarshal(said, out)
	}
	var up ChangeBundleUpload
	if err := post(base, ChangeBundleRequest{Head: c.Head, Base: c.Base, Bytes: int64(len(b)), SHA256: hex.EncodeToString(sum[:])}, &up); err != nil {
		return err
	}
	if up.URL == "" {
		return nil // it has it
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPut, up.URL, bytes.NewReader(b))
	if err != nil {
		return errors.New("the upload URL is not usable")
	}
	if store == nil {
		store = &http.Client{}
	}
	res, err := store.Do(req)
	if err != nil {
		return errors.New("object storage did not take it") // the error names the URL
	}
	defer func() { _ = res.Body.Close() }()
	if res.StatusCode/100 != 2 {
		return fmt.Errorf("object storage answered %s", res.Status)
	}
	return post(base+"/"+up.ID+"/complete", struct{}{}, &struct{}{})
}
