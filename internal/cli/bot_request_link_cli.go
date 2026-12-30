package cli

var _ = addRequestOp("link", requestOp{flag: "answer", number: true, whyOptional: true,
	help: `  request link [--turn <id>] --id <message number> --answer <message number> [--why <text>|@<file>|-]
      An old request whose end is unknown was answered by the bot's message --answer, whichever bot carries it.`})
