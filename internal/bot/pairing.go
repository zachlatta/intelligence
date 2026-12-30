package bot

import "github.com/zachlatta/intelligence/internal/redact"

// hidePairing is text as a message, a topic or what is kept beside them holds it: without the tokens of T3
// pairing links, as whoever has one can pair. Text is hidden as it comes in, so that what is compared with a stored
// message (a client's second try, a final answer posted already) reads as that does, and again in each
// statement that writes a message, which the tests check.
func hidePairing(text string) string { return redact.Pairing(text) }
