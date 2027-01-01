package hostclient

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"syscall"

	"github.com/zachlatta/intelligence/internal/attachment"
	"github.com/zachlatta/intelligence/internal/runner"
)

// materializeImages writes images' delivery copies under cwd (at Image.Path). Canonical bytes live
// in Postgres; these private host copies are recreated on each delivery.
func materializeImages(cwd string, images []attachment.Image) error {
	if len(images) == 0 {
		return nil
	}
	if err := checkImages(images); err != nil {
		return err
	}
	// Root keeps a repository's symlink from redirecting writes outside its working directory.
	root, err := os.OpenRoot(cwd)
	if err != nil {
		return fmt.Errorf("write image attachment: %w", err)
	}
	defer root.Close()
	return writeImages(root, images)
}

// materializeInRun is materializeImages for an agent that works in cwd, a directory of run's container. The run's
// agents may have put a link anywhere in the run's directory, so nothing in it is opened but through an os.Root of it.
func (w *Watcher) materializeInRun(run, cwd string, images []attachment.Image) error {
	if len(images) == 0 {
		return nil
	}
	if err := checkImages(images); err != nil {
		return err
	}
	rel, err := filepath.Rel(runner.WorkDir, cwd)
	if err != nil || !filepath.IsLocal(rel) {
		return fmt.Errorf("write image attachment: the agent works in %q, which is not in the run's %s", cwd, runner.WorkDir)
	}
	dir, err := w.RunContainers.RunWorkDir(run)
	if err != nil {
		return fmt.Errorf("write image attachment: %w", err)
	}
	work, err := os.OpenRoot(dir)
	if err != nil {
		return fmt.Errorf("write image attachment: %w", err)
	}
	defer work.Close()
	root, err := work.OpenRoot(rel)
	if err != nil {
		return fmt.Errorf("write image attachment: %w", err)
	}
	defer root.Close()
	if err := hideFromGit(root); err != nil {
		return fmt.Errorf("write image attachment: %w", err)
	}
	return writeImages(root, images)
}

// hideFromGit has Git ignore the attachments in root, for a repository that does not ignore them itself: a
// checkpoint of the run, a sign-off's change and a commit of all files then leave them out.
func hideFromGit(root *os.Root) error {
	if err := root.MkdirAll(attachment.Dir, 0700); err != nil {
		return err
	}
	f, err := root.OpenFile(filepath.Join(attachment.Dir, ".gitignore"), os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
	if errors.Is(err, os.ErrExist) {
		return nil
	}
	if err != nil {
		return err
	}
	_, err = f.WriteString("*\n")
	return errors.Join(err, f.Close())
}

// checkImages checks that images are ones the server can have sent, before anything is written.
func checkImages(images []attachment.Image) error {
	if len(images) > attachment.MaxCount {
		return fmt.Errorf("too many image attachments")
	}
	total := 0
	for _, img := range images {
		if len(img.ID) != 36 || !attachment.Reference.MatchString("[attachment:"+img.ID+"]") {
			return fmt.Errorf("invalid attachment ID")
		}
		media, err := attachment.ValidateFile(img.Name, img.Data)
		if err != nil {
			return err
		}
		if media != img.MediaType {
			return fmt.Errorf("attachment type mismatch")
		}
		if total += len(img.Data); total > attachment.MaxTotal {
			return fmt.Errorf("too many image attachments")
		}
	}
	return nil
}

func writeImages(root *os.Root, images []attachment.Image) error {
	if err := root.MkdirAll(attachment.Dir, 0700); err != nil {
		return fmt.Errorf("write image attachment: %w", err)
	}
	for _, img := range images {
		if err := writeImage(root, img); err != nil {
			return fmt.Errorf("write image attachment: %w", err)
		}
	}
	return nil
}

// writeImage creates img's copy in root, accepting an identical copy but never overwriting a file.
func writeImage(root *os.Root, img attachment.Image) error {
	path := filepath.FromSlash(img.Path())
	f, err := root.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
	if errors.Is(err, os.ErrExist) {
		existing, err := root.OpenFile(path, os.O_RDONLY|syscall.O_NONBLOCK, 0) // a pipe there has no one waiting
		if err != nil {
			return err
		}
		defer existing.Close()
		old, err := io.ReadAll(io.LimitReader(existing, int64(len(img.Data))+1))
		if err != nil {
			return err
		}
		if !bytes.Equal(old, img.Data) {
			return fmt.Errorf("attachment path already exists with different contents")
		}
		return nil
	}
	if err != nil {
		return err
	}
	if _, err := f.Write(img.Data); err != nil {
		f.Close()
		return err
	}
	return f.Close()
}

// Resolve the session's current directory when actually sending, including after a queue wait.
func (w *Watcher) prepareMessageImages(a AgentArgs) error {
	if len(a.Attachments) == 0 {
		return nil
	}
	w.mu.Lock()
	ag, ok := w.agents[a.AgentID]
	cwd := ag.Cwd
	if cwd == "" {
		cwd = w.workspaces[ag.WorkspaceID].Directory
	}
	w.mu.Unlock()
	if !ok || cwd == "" {
		return fmt.Errorf("cannot locate agent %s for image delivery", a.AgentID)
	}
	home, _ := os.UserHomeDir()
	return materializeImages(expandHome(cwd, home), a.Attachments)
}
