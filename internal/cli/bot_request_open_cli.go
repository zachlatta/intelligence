package cli

var _ = addRequestOp("open", requestOp{flag: "carrier",
	help: `  request open [--turn <id>] --id <message number> --carrier <slug> --why <text>|@<file>|-
      An old request whose end is unknown still needs one, and the live bot --carrier takes it.`})
