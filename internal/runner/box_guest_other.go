//go:build !linux

package runner

import (
	"context"
	"errors"
)

func runBoxGuest(context.Context, *Config) error { return errors.New("box guests require Linux") }
