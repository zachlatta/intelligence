package web

import (
	"bytes"
	"crypto/sha256"
	_ "embed"
	"encoding/hex"
	"fmt"
	"net/http"
	"regexp"
	"sync"
)

//go:embed dist/bots_saved.js
var botsSavedJS []byte

var botsSavedScript = zippedAsset("bots_saved.js", "text/javascript; charset=utf-8", botsSavedJS)

// The static Bots page (README, Bots: Pages), which the service worker (sw.js) keeps on the device: the page
// GET /bots sends without anything of an account, or of a sign-in, in it. The worker answers with it for a
// chat that is saved on the device, and when the server cannot be reached.
//
// It names each script and style sheet of its own by the hash of what is in it (?shell=<hash>), and the server
// answers that address with that very content or not at all (shellAsset). So a page kept on a device goes with
// the files it was made for, or fails: never an old script with a new style sheet, whatever a deploy does meanwhile.

// assetHashes is each asset's hash by its name, for the ?shell= addresses.
var assetHashes sync.Map

// shellQuery is the query parameter that says which content of an asset is asked for.
const shellQuery = "shell"

// assetHash notes and returns the hash of the asset name.
func assetHash(name string, body []byte) string {
	sum := sha256.Sum256(body)
	hash := hex.EncodeToString(sum[:8])
	assetHashes.Store(name, hash)
	return hash
}

// shellAsset answers a request for another content of an asset than the one there is, and reports whether it
// did. What a ?shell= address has never changes, so a browser may keep it.
func shellAsset(w http.ResponseWriter, r *http.Request, hash string) (refused bool) {
	want := r.URL.Query().Get(shellQuery)
	if want == "" {
		return false
	}
	if want != hash {
		w.Header().Set("Cache-Control", "no-store")
		http.Error(w, "another version of this file is served now", http.StatusNotFound)
		return true
	}
	w.Header().Set("Cache-Control", "public, max-age=31536000, immutable")
	return false
}

var shellFileRe = regexp.MustCompile(`((?:src|href)="/)([\w.-]+\.(?:js|css))"`)

// botsShellPage makes the static page, which is the same for every reader.
func botsShellPage(cfg Config) ([]byte, error) {
	var b bytes.Buffer
	if err := botsNextTmpl.ExecuteTemplate(&b, "botsnext", map[string]any{"Title": "Bots", "Dictation": dictationPath(cfg), "Outliner": cfg.OutlinerURL, "Policy": strictMetaPolicy(cfg), "Shell": true}); err != nil {
		return nil, fmt.Errorf("the static Bots page: %w", err)
	}
	var unknown error
	page := shellFileRe.ReplaceAllFunc(b.Bytes(), func(m []byte) []byte {
		p := shellFileRe.FindSubmatch(m)
		hash, ok := assetHashes.Load(string(p[2]))
		if !ok {
			unknown = fmt.Errorf("the static Bots page: %s is not an asset", p[2])
		}
		return fmt.Appendf(nil, `%s%s?%s=%s"`, p[1], p[2], shellQuery, hash)
	})
	return page, unknown
}

// botsShell is GET /bots-shell: the static Bots page. It needs no sign-in, as nothing in it is anyone's.
func botsShell(cfg Config) http.HandlerFunc {
	page, err := botsShellPage(cfg)
	return func(w http.ResponseWriter, _ *http.Request) {
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		framedHere(w)
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.Header().Set("Cache-Control", "no-store")
		_, _ = w.Write(page)
	}
}
