package main

import (
	"crypto/subtle"
	"errors"
	"fmt"
	"io"
	"os"
	"runtime"

	"golang.org/x/term"
)

// runUnlockSecretSet reads the desktop password from a terminal with echo
// disabled. It deliberately has no stdin-file or command-line mode: either
// could leave the password in shell history, a script, or a CI log.
func runUnlockSecretSet(input *os.File, output io.Writer) error {
	if runtime.GOOS != "linux" {
		return errors.New("desktop unlock currently supports Linux with Hyprland and Hyprlock")
	}
	if input == nil || !term.IsTerminal(int(input.Fd())) {
		return errors.New("run gaur-share unlock-secret set from an interactive terminal")
	}
	paths, err := defaultUnlockSecretPaths()
	if err != nil {
		return err
	}
	if err := ensureUnlockPrivateDir(paths.envFile); err != nil {
		return fmt.Errorf("secure unlock config directory: %w", err)
	}

	fmt.Fprint(output, "Desktop password: ")
	password, err := term.ReadPassword(int(input.Fd()))
	fmt.Fprintln(output)
	if err != nil {
		return fmt.Errorf("read desktop password: %w", err)
	}
	defer wipeBytes(password)

	fmt.Fprint(output, "Confirm desktop password: ")
	confirmation, err := term.ReadPassword(int(input.Fd()))
	fmt.Fprintln(output)
	if err != nil {
		return fmt.Errorf("read password confirmation: %w", err)
	}
	defer wipeBytes(confirmation)
	if len(password) != len(confirmation) || subtle.ConstantTimeCompare(password, confirmation) != 1 {
		return errors.New("passwords do not match")
	}
	if err := validateUnlockPassword(password); err != nil {
		return err
	}
	if err := setUnlockSecret(paths, password); err != nil {
		return err
	}
	fmt.Fprintln(output, "Encrypted desktop unlock credential configured.")
	return nil
}

func runUnlockSecretClear() error {
	paths, err := defaultUnlockSecretPaths()
	if err != nil {
		return err
	}
	if err := clearUnlockSecret(paths); err != nil {
		return err
	}
	fmt.Println("Removed the encrypted desktop unlock credential and its key.")
	return nil
}
