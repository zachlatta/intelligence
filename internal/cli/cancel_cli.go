package cli

import (
	"cmp"
	"errors"
	"flag"
	"strings"

	"github.com/zachlatta/intelligence/internal/workflow"
)

type cancelFlags struct {
	workflow.CancelFields
}

func (c *cancelFlags) flags(fs *flag.FlagSet) {
	fs.StringVar(&c.ReplacedBy, "replaced-by", "", "")
	fs.StringVar(&c.FinishedIn, "finished-in", "", "")
	fs.StringVar(&c.DroppedBecause, "dropped-because", "", "")
}

func (c cancelFlags) checkCLI() error {
	if c.Count() != 1 || strings.TrimSpace(cmp.Or(c.ReplacedBy, c.FinishedIn, c.DroppedBecause)) == "" {
		return errors.New("cancel needs one of " + workflow.CancelOptions)
	}
	return nil
}

// resolve reads --dropped-because with read, checks the options and returns the event's text, msg if given.
func (c *cancelFlags) resolve(read func(name, raw string) (string, error), msg string) (string, error) {
	why, err := read("--dropped-because", c.DroppedBecause)
	if err != nil {
		return "", err
	}
	c.DroppedBecause = why
	return c.Reason(msg), c.checkCLI()
}
