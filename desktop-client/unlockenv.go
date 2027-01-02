package main

import (
	"bytes"
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"unicode"
	"unicode/utf8"
)

const (
	unlockKeyBytes          = 32
	unlockMaxPasswordBytes  = 1024
	unlockMaxEncryptedBytes = 16 * 1024
	unlockPasswordEnvName   = "GAURPN_DESKTOP_PASSWORD="
	unlockEnvFileName       = "unlock.env.enc"
	unlockKeyFileName       = "unlock.key"
	unlockPrivateFileMode   = 0o600
	unlockPrivateDirMode    = 0o700
	unlockMaxReadAheadBytes = 1
)

var (
	// The version is part of the magic and the GCM additional authenticated
	// data. A future format must use a new magic rather than guessing how to
	// decode an older file.
	unlockEnvMagic = []byte("GAURPN-UNLOCK-ENV\x00\x01")

	errUnlockNotConfigured = errors.New("desktop unlock is not configured; run gaur-share unlock-secret set")
)

type unlockSecretPaths struct {
	envFile string
	keyFile string
}

func defaultUnlockSecretPaths() (unlockSecretPaths, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return unlockSecretPaths{}, fmt.Errorf("resolve home directory for unlock credential: %w", err)
	}
	if !filepath.IsAbs(home) {
		return unlockSecretPaths{}, errors.New("home directory for unlock credential must be an absolute path")
	}
	dir := filepath.Join(home, ".config", "gaur-share")
	return unlockSecretPaths{
		envFile: filepath.Join(dir, unlockEnvFileName),
		keyFile: filepath.Join(dir, unlockKeyFileName),
	}, nil
}

// validateUnlockPassword rejects input that wtype would turn into a control
// key instead of literal password text. Spaces, '=' and non-ASCII printable
// characters are valid and are preserved byte for byte.
func validateUnlockPassword(password []byte) error {
	if len(password) == 0 {
		return errors.New("desktop password is empty")
	}
	if len(password) > unlockMaxPasswordBytes {
		return fmt.Errorf("desktop password exceeds %d bytes", unlockMaxPasswordBytes)
	}
	if !utf8.Valid(password) {
		return errors.New("desktop password must be valid UTF-8")
	}
	for rest := password; len(rest) > 0; {
		r, size := utf8.DecodeRune(rest)
		if unicode.IsControl(r) {
			return errors.New("desktop password must not contain control characters")
		}
		rest = rest[size:]
	}
	return nil
}

func marshalUnlockEnv(password []byte) ([]byte, error) {
	if err := validateUnlockPassword(password); err != nil {
		return nil, err
	}
	plain := make([]byte, 0, len(unlockPasswordEnvName)+len(password)+1)
	plain = append(plain, unlockPasswordEnvName...)
	plain = append(plain, password...)
	plain = append(plain, '\n')
	return plain, nil
}

func parseUnlockEnv(plain []byte) ([]byte, error) {
	if len(plain) == 0 || plain[len(plain)-1] != '\n' {
		return nil, errors.New("encrypted env has an invalid plaintext encoding")
	}
	body := plain[:len(plain)-1]
	if !bytes.HasPrefix(body, []byte(unlockPasswordEnvName)) {
		return nil, errors.New("encrypted env is missing GAURPN_DESKTOP_PASSWORD")
	}
	password := body[len(unlockPasswordEnvName):]
	if err := validateUnlockPassword(password); err != nil {
		return nil, fmt.Errorf("encrypted env contains an invalid password: %w", err)
	}
	return append([]byte(nil), password...), nil
}

func wipeBytes(buf []byte) {
	for i := range buf {
		buf[i] = 0
	}
	runtime.KeepAlive(buf)
}

func encryptUnlockEnv(plain, key []byte) ([]byte, error) {
	if len(key) != unlockKeyBytes {
		return nil, fmt.Errorf("unlock key must be %d bytes", unlockKeyBytes)
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return nil, err
	}
	nonce := make([]byte, gcm.NonceSize())
	if _, err := rand.Read(nonce); err != nil {
		return nil, fmt.Errorf("generate unlock nonce: %w", err)
	}
	defer wipeBytes(nonce)

	sealed := make([]byte, 0, len(unlockEnvMagic)+len(nonce)+len(plain)+gcm.Overhead())
	sealed = append(sealed, unlockEnvMagic...)
	sealed = append(sealed, nonce...)
	sealed = gcm.Seal(sealed, nonce, plain, unlockEnvMagic)
	return sealed, nil
}

func decryptUnlockEnv(sealed, key []byte) ([]byte, error) {
	if len(key) != unlockKeyBytes {
		return nil, fmt.Errorf("unlock key must be %d bytes", unlockKeyBytes)
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return nil, err
	}
	headerBytes := len(unlockEnvMagic) + gcm.NonceSize()
	if len(sealed) < headerBytes+gcm.Overhead() {
		return nil, errors.New("encrypted unlock env is truncated")
	}
	if !bytes.Equal(sealed[:len(unlockEnvMagic)], unlockEnvMagic) {
		return nil, errors.New("encrypted unlock env has an unsupported format")
	}
	nonce := sealed[len(unlockEnvMagic):headerBytes]
	plain, err := gcm.Open(nil, nonce, sealed[headerBytes:], unlockEnvMagic)
	if err != nil {
		return nil, errors.New("could not authenticate the encrypted unlock env")
	}
	return plain, nil
}

func readPrivateFile(path string, maxBytes int) ([]byte, error) {
	info, err := os.Lstat(path)
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() {
		return nil, fmt.Errorf("%s is not a regular file", path)
	}
	if info.Mode().Perm()&0o077 != 0 {
		return nil, fmt.Errorf("%s must not be accessible by group or other users", path)
	}
	file, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer file.Close()
	openedInfo, err := file.Stat()
	if err != nil {
		return nil, err
	}
	if !os.SameFile(info, openedInfo) {
		return nil, fmt.Errorf("%s changed while it was being opened", path)
	}
	if !openedInfo.Mode().IsRegular() || openedInfo.Mode().Perm()&0o077 != 0 {
		return nil, fmt.Errorf("%s failed its opened-file permission check", path)
	}
	data, err := io.ReadAll(io.LimitReader(file, int64(maxBytes)+unlockMaxReadAheadBytes))
	if err != nil {
		return nil, err
	}
	if len(data) > maxBytes {
		return nil, fmt.Errorf("%s exceeds %d bytes", path, maxBytes)
	}
	return data, nil
}

func writePrivateFileAtomic(path string, data []byte) (retErr error) {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, unlockPrivateDirMode); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dir, ".unlock-*")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	defer func() {
		if tmp != nil {
			_ = tmp.Close()
		}
		if retErr != nil {
			_ = os.Remove(tmpName)
		}
	}()
	if err := tmp.Chmod(unlockPrivateFileMode); err != nil {
		return err
	}
	if _, err := tmp.Write(data); err != nil {
		return err
	}
	if err := tmp.Sync(); err != nil {
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	tmp = nil
	if err := os.Rename(tmpName, path); err != nil {
		return err
	}
	return nil
}

func ensureUnlockPrivateDir(path string) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, unlockPrivateDirMode); err != nil {
		return err
	}
	info, err := os.Lstat(dir)
	if err != nil {
		return err
	}
	if !info.IsDir() {
		return fmt.Errorf("%s is not a real directory", dir)
	}
	if info.Mode().Perm()&0o077 != 0 {
		if err := os.Chmod(dir, unlockPrivateDirMode); err != nil {
			return err
		}
	}
	after, err := os.Lstat(dir)
	if err != nil {
		return err
	}
	if !os.SameFile(info, after) || !after.IsDir() || after.Mode().Perm()&0o077 != 0 {
		return fmt.Errorf("%s changed during its permission check", dir)
	}
	return nil
}

// setUnlockSecret encrypts the password in memory and writes only ciphertext.
// An existing valid key is reused, so a password change replaces only the
// encrypted env and never leaves a new key paired with an older ciphertext.
func setUnlockSecret(paths unlockSecretPaths, password []byte) error {
	return withUnlockCredentialLock(paths, func() error {
		return setUnlockSecretLocked(paths, password)
	})
}

func setUnlockSecretLocked(paths unlockSecretPaths, password []byte) error {
	plain, err := marshalUnlockEnv(password)
	if err != nil {
		return err
	}
	defer wipeBytes(plain)

	key, err := readPrivateFile(paths.keyFile, unlockKeyBytes)
	newKey := errors.Is(err, os.ErrNotExist)
	if newKey {
		key = make([]byte, unlockKeyBytes)
		if _, err := rand.Read(key); err != nil {
			return fmt.Errorf("generate unlock key: %w", err)
		}
	} else if err != nil {
		return fmt.Errorf("read existing unlock key: %w", err)
	}
	defer wipeBytes(key)
	if len(key) != unlockKeyBytes {
		return fmt.Errorf("unlock key must be exactly %d bytes", unlockKeyBytes)
	}

	sealed, err := encryptUnlockEnv(plain, key)
	if err != nil {
		return err
	}
	defer wipeBytes(sealed)

	if err := ensureUnlockPrivateDir(paths.envFile); err != nil {
		return err
	}
	if err := ensureUnlockPrivateDir(paths.keyFile); err != nil {
		return err
	}
	if newKey {
		if err := writePrivateFileAtomic(paths.keyFile, key); err != nil {
			return fmt.Errorf("write unlock key: %w", err)
		}
	}
	if err := writePrivateFileAtomic(paths.envFile, sealed); err != nil {
		if newKey {
			_ = os.Remove(paths.keyFile)
		}
		return fmt.Errorf("write encrypted unlock env: %w", err)
	}
	return nil
}

// readUnlockPassword is called only after the desktop unlock helper has
// confirmed an active Hyprlock session. No daemon startup path calls it.
func readUnlockPassword(paths unlockSecretPaths) ([]byte, error) {
	var password []byte
	err := withUnlockCredentialLock(paths, func() error {
		var err error
		password, err = readUnlockPasswordLocked(paths)
		return err
	})
	return password, err
}

func readUnlockPasswordLocked(paths unlockSecretPaths) ([]byte, error) {
	key, err := readPrivateFile(paths.keyFile, unlockKeyBytes)
	if errors.Is(err, os.ErrNotExist) {
		return nil, errUnlockNotConfigured
	}
	if err != nil {
		return nil, fmt.Errorf("read unlock key: %w", err)
	}
	defer wipeBytes(key)
	if len(key) != unlockKeyBytes {
		return nil, fmt.Errorf("unlock key must be exactly %d bytes", unlockKeyBytes)
	}

	sealed, err := readPrivateFile(paths.envFile, unlockMaxEncryptedBytes)
	if errors.Is(err, os.ErrNotExist) {
		return nil, errUnlockNotConfigured
	}
	if err != nil {
		return nil, fmt.Errorf("read encrypted unlock env: %w", err)
	}
	defer wipeBytes(sealed)
	plain, err := decryptUnlockEnv(sealed, key)
	if err != nil {
		return nil, err
	}
	defer wipeBytes(plain)
	password, err := parseUnlockEnv(plain)
	if err != nil {
		return nil, err
	}
	return password, nil
}

func clearUnlockSecret(paths unlockSecretPaths) error {
	return withUnlockCredentialLock(paths, func() error {
		return clearUnlockSecretLocked(paths)
	})
}

func clearUnlockSecretLocked(paths unlockSecretPaths) error {
	if err := os.Remove(paths.envFile); err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("remove encrypted unlock env: %w", err)
	}
	if err := os.Remove(paths.keyFile); err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("remove unlock key: %w", err)
	}
	return nil
}
