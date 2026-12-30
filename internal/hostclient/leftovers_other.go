//go:build !linux

package hostclient

import "context"

// leftovers ends an ended run's leftover commands on Linux only (leftovers_linux.go). Elsewhere the
// agents' turns are stopped and the result says that their processes were not looked at.
type leftovers struct {
	ended     int
	unchecked bool
	stopped   map[string]bool
}

func (l *leftovers) note(int, []string)                                  { l.unchecked = true }
func (l *leftovers) end(context.Context, int, []string, func() []string) {}
func (l *leftovers) working(int, []string) bool                          { return false }
func (l *leftovers) shellGone(int, string) bool                          { return false }
func (l *leftovers) notEnded() []string                                  { return nil }
func (l *leftovers) leftAlone() []string                                 { return nil }
