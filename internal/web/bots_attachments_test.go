package web

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"image"
	"image/png"
	"net/http"
	"strings"
	"testing"

	"github.com/zachlatta/intelligence/internal/dbtest"
)

// uploadFile posts one file to /api/attachments and returns its id and reference.
func uploadFile(t *testing.T, h http.Handler, name string, data []byte) (string, string) {
	t.Helper()
	body, _ := json.Marshal(map[string]string{"name": name, "data": base64.StdEncoding.EncodeToString(data)})
	rec := call(t, h, http.MethodPost, "/api/attachments", string(body), sameOriginFetch)
	if rec.Code != http.StatusCreated {
		t.Fatalf("upload %s: %d %s", name, rec.Code, rec.Body)
	}
	var out struct{ ID, Reference string }
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatal(err)
	}
	return out.ID, out.Reference
}

// TestBotChatSendsImagesAndFiles: the bot page's composer has the shared file and image picker,
// a message's attachments show in the chat as a preview (an image) or a named file, never as
// raw references, and a message cannot send a file that is not the account's.
func TestBotChatSendsImagesAndFiles(t *testing.T) {
	t.Parallel()
	d := dbtest.New(t)
	h := newServer(t, d, d.Owner, "v")
	seedBotPages(t, h)
	var img bytes.Buffer
	if err := png.Encode(&img, image.NewRGBA(image.Rect(0, 0, 2, 2))); err != nil {
		t.Fatal(err)
	}
	imgID, imgRef := uploadFile(t, h, "whiteboard.png", img.Bytes())
	docID, docRef := uploadFile(t, h, "q4 <plan>.csv", []byte("a,b\n1,2\n"))
	msg, _ := json.Marshal(map[string]string{"text": "What do you make of these?\n\nAttached files:\n" + imgRef + "\n" + docRef})
	if rec := call(t, h, http.MethodPost, "/api/bots/chief/messages", string(msg), sameOriginFetch); rec.Code != http.StatusCreated {
		t.Fatalf("message = %d %s", rec.Code, rec.Body)
	}
	bad, _ := json.Marshal(map[string]string{"text": "See [attachment:00000000-0000-4000-8000-000000000009]"})
	if rec := call(t, h, http.MethodPost, "/api/bots/chief/messages", string(bad), sameOriginFetch); rec.Code != http.StatusBadRequest {
		t.Fatalf("unknown attachment = %d %s, want 400", rec.Code, rec.Body)
	}

	page := get(t, h, "/bots/chief", nil)
	if page.Code != http.StatusOK {
		t.Fatalf("/bots/chief = %d", page.Code)
	}
	body := page.Body.String()
	for _, want := range []string{
		`src="/attachments.js"`, `id="bot-attachments"`,
		`data-attachment-id="` + imgID + `"`, `data-media-type="image/png"`, `whiteboard.png`,
		`data-attachment-id="` + docID + `"`, `data-media-type="text/csv"`, `q4 &lt;plan&gt;.csv`,
	} {
		if !strings.Contains(body, want) {
			t.Errorf("/bots/chief lacks %q", want)
		}
	}
	if strings.Contains(body, "[attachment:") || strings.Contains(body, "q4 <plan>") {
		t.Error("a raw reference or an unescaped file name reached the chat")
	}
}

func TestBotMessageHTMLShowsOnlyReferencesInText(t *testing.T) {
	t.Parallel()
	id := "00000000-0000-4000-8000-000000000001"
	files := map[string]botAttachment{id: {Name: `a"b.png`, MediaType: "image/png"}}
	got := botMessageHTML("Here [attachment:"+id+"] and [a link](https://example.com/[attachment:"+id+"]) and [attachment:00000000-0000-4000-8000-000000000002]", files)
	for _, want := range []string{
		`<span class="bot-attachment" data-attachment-id="` + id + `" data-media-type="image/png" data-name="a&#34;b.png">a&#34;b.png</span>`,
		`<a href="https://example.com/%5Battachment:` + id + `%5D">a link</a>`,
		`file unavailable`,
	} {
		if !strings.Contains(got, want) {
			t.Errorf("html lacks %q:\n%s", want, got)
		}
	}
}
