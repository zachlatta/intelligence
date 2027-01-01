//go:build !linux

package runner

import (
	"context"
	"errors"
)

func runPersonal(context.Context, *Config) error { return errors.New("box guests require Linux") }
