//go:build !linux

package main

import (
	"context"
	"errors"
)

func runDesktopUnlock(context.Context) error {
	return errors.New("desktop unlock currently supports Linux with Hyprland and Hyprlock")
}
