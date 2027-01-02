package main

import (
	"bytes"
	"testing"
)

func TestUnlockEnvCryptoRoundTrip(t *testing.T) {
	key := bytes.Repeat([]byte{0x42}, unlockKeyBytes)
	want := []byte(" printable ≡ password=with spaces ")
	plain, err := marshalUnlockEnv(want)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	defer wipeBytes(plain)
	sealed, err := encryptUnlockEnv(plain, key)
	if err != nil {
		t.Fatalf("encrypt: %v", err)
	}
	defer wipeBytes(sealed)
	if bytes.Contains(sealed, want) || bytes.Contains(sealed, []byte(unlockPasswordEnvName)) {
		t.Fatal("plaintext leaked into ciphertext")
	}
	decoded, err := decryptUnlockEnv(sealed, key)
	if err != nil {
		t.Fatalf("decrypt: %v", err)
	}
	defer wipeBytes(decoded)
	got, err := parseUnlockEnv(decoded)
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	defer wipeBytes(got)
	if !bytes.Equal(got, want) {
		t.Fatal("crypto round trip changed the password")
	}
}

func TestDecryptUnlockEnvRejectsWrongKeyTamperingAndTruncation(t *testing.T) {
	key := bytes.Repeat([]byte{0x42}, unlockKeyBytes)
	plain, err := marshalUnlockEnv([]byte("test password"))
	if err != nil {
		t.Fatal(err)
	}
	defer wipeBytes(plain)
	sealed, err := encryptUnlockEnv(plain, key)
	if err != nil {
		t.Fatalf("encrypt: %v", err)
	}

	t.Run("wrong key", func(t *testing.T) {
		wrong := bytes.Repeat([]byte{0x24}, unlockKeyBytes)
		if _, err := decryptUnlockEnv(sealed, wrong); err == nil {
			t.Fatal("wrong key authenticated")
		}
	})
	t.Run("ciphertext tampering", func(t *testing.T) {
		tampered := append([]byte(nil), sealed...)
		tampered[len(tampered)-1] ^= 1
		if _, err := decryptUnlockEnv(tampered, key); err == nil {
			t.Fatal("tampered ciphertext authenticated")
		}
	})
	t.Run("header tampering", func(t *testing.T) {
		tampered := append([]byte(nil), sealed...)
		tampered[0] ^= 1
		if _, err := decryptUnlockEnv(tampered, key); err == nil {
			t.Fatal("tampered header authenticated")
		}
	})
	t.Run("truncated", func(t *testing.T) {
		if _, err := decryptUnlockEnv(sealed[:len(sealed)-1], key); err == nil {
			t.Fatal("truncated ciphertext authenticated")
		}
	})
}

func TestValidateUnlockPasswordRejectsControlsAndInvalidUTF8(t *testing.T) {
	tests := []struct {
		name     string
		password []byte
	}{
		{name: "empty", password: []byte{}},
		{name: "too long", password: bytes.Repeat([]byte{'x'}, unlockMaxPasswordBytes+1)},
		{name: "newline", password: []byte("bad\npassword")},
		{name: "carriage return", password: []byte("bad\rpassword")},
		{name: "tab", password: []byte("bad\tpassword")},
		{name: "escape", password: []byte("bad\x1bpassword")},
		{name: "nul", password: []byte("bad\x00password")},
		{name: "invalid utf8", password: []byte{0xff, 0xfe}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if err := validateUnlockPassword(tc.password); err == nil {
				t.Fatal("invalid password was accepted")
			}
		})
	}

	valid := []byte(" spaces and = and printable Ω are valid ")
	if err := validateUnlockPassword(valid); err != nil {
		t.Fatalf("printable password rejected: %v", err)
	}
}

func TestParseUnlockEnvRejectsMalformedPlaintext(t *testing.T) {
	tests := []string{
		"",
		"GAURPN_DESKTOP_PASSWORD=missing-newline",
		"OTHER_NAME=value\n",
		"GAURPN_DESKTOP_PASSWORD=\n",
		"GAURPN_DESKTOP_PASSWORD=one\ntwo\n",
	}
	for _, plain := range tests {
		if _, err := parseUnlockEnv([]byte(plain)); err == nil {
			t.Fatalf("malformed env %q was accepted", plain)
		}
	}
}
