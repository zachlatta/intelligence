package workflow

import "testing"

func TestCardNeedsOwnerCitations(t *testing.T) {
	t.Parallel()
	for _, text := range []string{
		"Asked by garden-bot in message 12.",
		"Tidy the plan, requested separately by Fern in message 12. Nothing else changes.",
		"As asked in message 12, check the plan",
		"Fern said yes in message 12",
		"Fern agreed in messages 12 and 14.",
		"Asked by Fern in Channels message 12.",
		"Fern said yes in topic 0a1b2c3d message 12.",
		"Requested in messages 12, 14, and 16: check the plan",
		"Check the plan (message 12)",
		"Check the plan (messages 12 and 14) before planting",
		"Check the plan (Channels message 12).",
		"Check the plan (fern, Channels message 12).",
		"Check the plan (main chat, message 12).",
		"Asked by Fern (topic 0a1b2c3d, message 12). Check paths.",
		"Order from Fern, topic 0a1b2c3d message 12.",
		"Go from Fern in Channels message 12.",
	} {
		if cardNeedsOwner(text) {
			t.Errorf("citation went to the owner: %q", text)
		}
	}
	for _, text := range []string{
		// Orders to write to people, and forms that could be one.
		"Message 300 guests",
		"message 3 neighbours",
		"message 5551234567",
		"Message 12",
		"message 12, then message 14",
		"send message 12 to the guest",
		"Tell them about it in message 12 to the guest",
		"As asked in message 12 to the guest",
		"As asked, message 12.",
		"As asked in topic 0a1b2c3d, message 300 guests",
		"When guests check in message 12.",
		"After topic 0a1b2c3d, message 12.",
		"In the main chat, message 12.",
		"Check the plan (message 300 guests)",
		"Check the plan (message 12, then wait)",
		"Check the plan (afterwards, message 12)",
		"Check the plan (message 5551234567)",
		"Check the plan (message 555-1234)",
		"Asked by Fern in message 5551234567.",
		"Asked by Fern in message 555 1234.",
		"Asked by Fern in message 1,200 guests",
		"Asked by Fern in messages 12 and 300 guests",
		"Asked by Fern in messages 12, 300 guests",
		"Asked by Fern in message 12, message 300 guests",
		"Asked by Fern in message 12.5",
		"Asked by Fern in message twelve.",
		"Asked by Fern in a message.",
		"Asked by message in message 12.",
		// A clause that ends in a comma, then what may be an order.
		"Requested in message 12, message 14.",
		"Fern said yes in topic 0a1b2c3d, message 12.",
		"As asked in message 12, message 300.",
		"As asked by Fern in message 12, message 300.",
		"As asked in message 12, message 88222.",
		"As asked in message 12, message 3, 4 and 5.",
		"Once approved in message 12, message 300, then close the plan.",
		"As asked in message 12, and message 300.",
		"As asked in message 12 and message 300.",
		"Once approved in Channels, message 300.",
		"Once approved in main chat, message 300.",
		"Once approved, main chat message 300.",
		"Once Fern said yes in topic 0a1b2c3d, message 300.",
		"After the order from Fern, message 300.",
		"After the order from Fern, topic 0a1b2c3d, message 300.",
		"After the order from Fern in Channels, message 300.",
		"Check the plan (message 12, message 300)",
		// A citation hides no other word, beside it or elsewhere.
		"Pay the supplier, as asked in message 12.",
		"Grant access (message 12)",
		"Delete the old plan (message 12)",
		"As asked in message 12, message the guest",
		"Message 300 guests (message 12)",
		"Call Sam (message 12)",
		"Text Sam, as asked in message 12.",
		"Asked by email in message 12.",
	} {
		if !cardNeedsOwner(text) {
			t.Errorf("owner missed: %q", text)
		}
	}
}
