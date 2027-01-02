//go:build !linux

package main

// The interactive feature refuses non-Linux systems. Keeping the credential
// helpers buildable elsewhere lets the portable crypto tests run unchanged.
func withUnlockCredentialLock(_ unlockSecretPaths, fn func() error) error {
	return fn()
}
