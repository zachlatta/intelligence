package bot

// A bot could once keep the prompt from before About you (legacyPrompt, bots.legacy_prompt). Every bot has the one
// prompt now: nothing reads the column or writes it, and it stays, false, for a server from before this. Stored
// proposals and their undo snapshots may still name the setting: they open, apply and are undone without it, but one
// that would turn it on is refused, as is a request that does.

var errOldPromptGone = bad("legacyPrompt cannot be turned on: the old prompt is gone, and every bot has the one prompt. Leave legacyPrompt out")

// oldPromptStaysGone is what Undo says of a bot that had the old prompt before the change.
const oldPromptStaysGone = "The old prompt: it is gone, so the bot keeps the one every bot has."

// noOldPrompt takes legacyPrompt in a request: false, which a page from before this still sends, changes nothing,
// and anything else is refused.
type noOldPrompt struct{}

func (*noOldPrompt) UnmarshalJSON(raw []byte) error {
	switch string(raw) {
	case "false", "null":
		return nil
	}
	return errOldPromptGone
}

// oldPrompt: s is of a bot on the old prompt.
func (s BotSnapshot) oldPrompt() bool { return s.LegacyPrompt != nil && *s.LegacyPrompt }
