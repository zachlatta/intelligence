package bot

import (
	"bytes"
	"fmt"
	"image"
	"image/png"
	"strings"
	"testing"

	"github.com/zachlatta/intelligence/internal/attachment"
	"github.com/zachlatta/intelligence/internal/hostclient"
)

// upload stores a file in account's attachments, as POST /api/attachments does, and returns its reference.
func (f *fixture) upload(account int64, name, media string, data []byte) (string, string) {
	f.t.Helper()
	var id string
	if err := f.d.Owner.QueryRow(f.ctx, `INSERT INTO attachments (account_id, name, media_type, data) VALUES ($1, $2, $3, $4) RETURNING id::text`,
		account, name, media, data).Scan(&id); err != nil {
		f.t.Fatal(err)
	}
	return id, "[attachment:" + id + "]"
}

func pngBytes(t *testing.T) []byte {
	t.Helper()
	var b bytes.Buffer
	if err := png.Encode(&b, image.NewRGBA(image.Rect(0, 0, 3, 2))); err != nil {
		t.Fatal(err)
	}
	return b.Bytes()
}

func TestPostMessageChecksItsAttachments(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	f.bot(f.ann, "chief")
	f.bot(f.bob, "chief")
	_, mine := f.upload(f.ann, "shot.png", "image/png", pngBytes(t))
	_, bobs := f.upload(f.bob, "bob.png", "image/png", pngBytes(t))

	if _, err := f.s.PostMessage(f.ctx, f.ann, owner, "chief", "", "What is this?\n\nAttached images:\n"+mine); err != nil {
		t.Fatalf("own attachment refused: %v", err)
	}
	// Another account's file, or one that does not exist, is not ann's to send.
	wantStatus(t, func() error { _, err := f.s.PostMessage(f.ctx, f.ann, owner, "chief", "", "Look "+bobs); return err }(), 400)
	wantStatus(t, func() error {
		_, err := f.s.PostMessage(f.ctx, f.ann, owner, "chief", "", "Look [attachment:00000000-0000-4000-8000-000000000009]")
		return err
	}(), 400)
	// More than the shared limits is refused before a turn queues.
	var many strings.Builder
	for range attachment.MaxCount + 1 {
		_, ref := f.upload(f.ann, "n.txt", "text/plain", []byte("n"))
		many.WriteString(ref + "\n")
	}
	wantStatus(t, func() error { _, err := f.s.PostMessage(f.ctx, f.ann, owner, "chief", "", many.String()); return err }(), 400)
	// Another agent's message never carries the owner's files to the bot.
	talker := Token(f.token(f.ann, "input"), "agent-8")
	wantStatus(t, func() error { _, err := f.s.PostMessage(f.ctx, f.ann, talker, "chief", "", "See "+mine); return err }(), 403)
	if n := f.countMessages(f.ann); n != 1 {
		t.Fatalf("messages stored = %d, want only the first", n)
	}
}

func (f *fixture) countMessages(account int64) int {
	f.t.Helper()
	var n int
	if err := f.d.Owner.QueryRow(f.ctx, `SELECT count(*) FROM bot_messages WHERE account_id = $1`, account).Scan(&n); err != nil {
		f.t.Fatal(err)
	}
	return n
}

func TestEngineSendsAMessagesAttachmentsWithItsTurn(t *testing.T) {
	t.Parallel()
	f := newEngineFixture(t)
	f.bot(f.ann, "chief")
	img := pngBytes(t)
	imgID, imgRef := f.upload(f.ann, "shot.png", "image/png", img)
	docID, docRef := f.upload(f.ann, "notes.csv", "text/csv", []byte("a,b\n1,2\n"))
	if _, err := f.s.PostMessage(f.ctx, f.ann, owner, "chief", "", "What do these say?\n\nAttached files:\n"+imgRef+"\n"+docRef); err != nil {
		t.Fatal(err)
	}
	f.pass()
	starts := f.commands(hostclient.BotTurnStartKind)
	if len(starts) != 1 {
		t.Fatalf("starts = %d", len(starts))
	}
	a := startArgs(t, starts[0])
	if len(a.Attachments) != 2 || a.Attachments[0].ID != imgID || !bytes.Equal(a.Attachments[0].Data, img) || a.Attachments[1].ID != docID ||
		a.Attachments[1].MediaType != "text/csv" {
		t.Fatalf("attachments = %+v", a.Attachments)
	}
	for _, p := range []string{a.Prompt, a.TurnPrompt} {
		if strings.Contains(p, "[attachment:") {
			t.Fatalf("prompt keeps a raw reference: %q", p)
		}
		for _, want := range []string{a.Attachments[0].Path(), a.Attachments[1].Path(), "notes.csv"} {
			if !strings.Contains(p, want) {
				t.Errorf("prompt lacks %q: %q", want, p)
			}
		}
	}
}

// A reference anywhere but in the turn's own messages (a bot file, say) is never resolved.
func TestEngineResolvesOnlyTheTurnsAttachments(t *testing.T) {
	t.Parallel()
	f := newEngineFixture(t)
	f.bot(f.ann, "chief")
	_, ref := f.upload(f.ann, "old.png", "image/png", pngBytes(t))
	if _, err := f.s.PutFile(f.ctx, f.ann, owner, "chief", "MEMORY.md", "Saw "+ref+" once.", ""); err != nil {
		t.Fatal(err)
	}
	if _, err := f.s.PostMessage(f.ctx, f.ann, owner, "chief", "", "Hello"); err != nil {
		t.Fatal(err)
	}
	f.pass()
	a := startArgs(t, f.commands(hostclient.BotTurnStartKind)[0])
	if len(a.Attachments) != 0 {
		t.Fatalf("attachments = %+v, want none", a.Attachments)
	}
}

// A bot with many files still gets its message's files: the files it sends with the turn make
// room for them in the host's frame.
func TestEngineMakesRoomForAttachmentsInTheHostFrame(t *testing.T) {
	t.Parallel()
	f := newEngineFixture(t)
	f.bot(f.ann, "chief")
	page := strings.Repeat("x", hostclient.BotFileMaxBytes-1024)
	for i := range 46 { // about 11.5 MiB of pages
		if _, err := f.s.PutFile(f.ctx, f.ann, owner, "chief", fmt.Sprintf("pages/p%02d.md", i), page, ""); err != nil {
			t.Fatal(err)
		}
	}
	var text strings.Builder
	text.WriteString("Two big logs:\n")
	for _, n := range []string{"a.log", "b.log"} {
		_, ref := f.upload(f.ann, n, "text/plain", bytes.Repeat([]byte("y"), attachment.MaxImage))
		text.WriteString(ref + "\n")
	}
	m, err := f.s.PostMessage(f.ctx, f.ann, owner, "chief", "", text.String())
	if err != nil {
		t.Fatal(err)
	}
	f.pass()
	starts := f.commands(hostclient.BotTurnStartKind)
	if len(starts) != 1 {
		turn, extra := f.turn(m.TurnID)
		t.Fatalf("starts = %d; turn %+v %v", len(starts), turn, extra)
	}
	if a := startArgs(t, starts[0]); len(a.Attachments) != 2 || len(a.Files) == 0 {
		t.Fatalf("attachments %d, files %d", len(a.Attachments), len(a.Files))
	}
}

// Messages that wait for one turn send their files together, so a message that would take them
// past the shared limits waits for a turn of its own.
func TestQueuedMessagesKeepTheirTurnsFilesWithinTheLimits(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	f.bot(f.ann, "chief")
	post := func(n int) Message {
		t.Helper()
		var text strings.Builder
		text.WriteString("Files:\n")
		for range n {
			_, ref := f.upload(f.ann, "n.txt", "text/plain", []byte("n"))
			text.WriteString(ref + "\n")
		}
		m, err := f.s.PostMessage(f.ctx, f.ann, owner, "chief", "", text.String())
		if err != nil {
			t.Fatal(err)
		}
		return m
	}
	first := post(5)
	if plain, err := f.s.PostMessage(f.ctx, f.ann, owner, "chief", "", "And a note."); err != nil || plain.TurnID != first.TurnID {
		t.Fatalf("a message without files joins the queued turn: %+v (%v)", plain, err)
	}
	if more := post(3); more.TurnID != first.TurnID {
		t.Fatalf("8 files in all should share the turn: %s, want %s", more.TurnID, first.TurnID)
	}
	if over := post(1); over.TurnID == first.TurnID {
		t.Fatal("a 9th file joined the queued turn")
	}
}

// A long message's attachments outlive its clipping: every reference of the turn's messages is
// in the turn prompt, so the queue delivers every file the chat shows as sent.
func TestTurnPromptKeepsEveryAttachmentOfClippedMessages(t *testing.T) {
	t.Parallel()
	ref := func(n int) string { return fmt.Sprintf("[attachment:00000000-0000-4000-8000-%012d]", n) }
	at := t0
	long := strings.Repeat("words ", messageBudget/6+500) + "\n\nAttached images:\n" + ref(1)
	for name, msgs := range map[string][]Message{
		"one long message": {{ID: 1, Origin: OriginOwner, Body: long, CreatedAt: at}},
		"a later message clipped to 200": {
			{ID: 1, Origin: OriginOwner, Body: strings.Repeat("x", messageBudget-10), CreatedAt: at},
			{ID: 2, Origin: OriginOwner, Body: strings.Repeat("y", 500) + "\n\nAttached files:\n" + ref(2) + "\n" + ref(3), CreatedAt: at},
		},
	} {
		_, turn := BuildPrompt(PromptInput{Bot: Bot{Slug: "chief", Name: "Chief"}, Turn: Turn{ID: "t-1", Kind: "message"}, Messages: msgs})
		var want []string
		for _, m := range msgs {
			want = append(want, attachmentIDs(m.Body)...)
		}
		if got := attachmentIDs(turn); strings.Join(got, ",") != strings.Join(want, ",") {
			t.Errorf("%s: turn prompt references %v, want %v", name, got, want)
		}
	}
}
