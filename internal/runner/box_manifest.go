package runner

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
)

// boxManifest covers the quiescent mount, including ignored files, stashes,
// untracked directories and every Git ref. Never follow links or run Git
// with the guest's config on the host. All manifests require confirmation.
func boxManifest(dir string) (string, error) {
	root, err := os.OpenRoot(dir)
	if err != nil {
		return "", err
	}
	defer root.Close()
	h := sha256.New()
	err = fs.WalkDir(root.FS(), ".", func(name string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		fmt.Fprintf(h, "%q %d %d\n", name, info.Mode(), info.Size())
		if info.Mode()&os.ModeSymlink != 0 {
			link, err := root.Readlink(filepath.FromSlash(name))
			if err != nil {
				return err
			}
			fmt.Fprintf(h, "%q\n", link)
		} else if info.Mode().IsRegular() {
			f, err := root.Open(filepath.FromSlash(name))
			if err != nil {
				return err
			}
			defer f.Close()
			if _, err = io.CopyN(h, f, info.Size()); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}
