package main

import (
	"crypto/rand"
	"encoding/json"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"strings"
)

type Config struct {
	RelayAddr       string
	TokenFile       string
	DeviceID        string
	SenderID        string
	Name            string
	InboxDir        string
	BrowseRoot      string
	PeersFile       string
	Clipboard       bool
	ClipboardSource string
	ClipboardSocket string
	LogFile         string
	AutoOpen        bool
	OnlyTrusted     bool
	Notifications   bool
	// AllowPromptlessScreen is an explicit local opt-in for trusted screen
	// requests. Its zero value keeps per-session confirmation enabled.
	AllowPromptlessScreen bool
	// ClockSync enables session-bound ping/pong latency metrics and backlog
	// catch-up. It defaults on; an explicit false config or flag preserves the
	// legacy camera stream for older peers.
	ClockSync bool

	// AccessKey is the ss:// key the off-tunnel relay link dials through. It
	// is read from config.json or GAURPN_ACCESS_KEY, never from a flag: a
	// secret on the command line lands in shell history.
	AccessKey string
	// RelayLink is auto, tunnel, or direct. Auto prefers the tunnel and falls
	// back to the access key, which is what makes sharing survive the VPN
	// being off without a second switch in the UI.
	RelayLink string

	// RequestMeta is set only by the send subprocess spawned for a pull
	// request. It carries the grant the requester expects echoed in the
	// sealed offer. It is never read from config.json.
	RequestMeta *requestMeta
}

func defaultInboxDir() string {
	home, err := os.UserHomeDir()
	if err != nil {
		return "./gaur-inbox"
	}
	return filepath.Join(home, "Downloads", "gaur-inbox")
}

// defaultBrowseRoot is the directory the daemon exposes to browse/fetch
// requests. It is the user's home by default; -browse-root narrows or widens
// it. The value is resolved through symlinks on every request, so a root that
// is itself a link still gets a correct containment check.
func defaultBrowseRoot() string {
	home, err := os.UserHomeDir()
	if err != nil {
		return "."
	}
	return home
}

// ensureInboxDir creates the inbox directory with owner-only permissions and
// tightens a pre-existing directory that other local users can read: the
// inbox holds received plaintext, and it is gaur's own directory. Modes
// stricter than 0700 are left untouched.
func ensureInboxDir(dir string) error {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	info, err := os.Stat(dir)
	if err != nil {
		return err
	}
	if !info.IsDir() {
		return fmt.Errorf("%s is not a directory", dir)
	}
	if info.Mode().Perm()&0o077 != 0 {
		if err := os.Chmod(dir, 0o700); err != nil {
			return err
		}
	}
	return nil
}

func defaultTokenFile() string {
	home, err := os.UserHomeDir()
	if err != nil {
		return "./cluster.key"
	}
	return filepath.Join(home, ".config", "gaur-share", "cluster.key")
}

func defaultConfigFile() string {
	home, err := os.UserHomeDir()
	if err != nil {
		return "./config.json"
	}
	return filepath.Join(home, ".config", "gaur-share", "config.json")
}

func defaultPeersFile() string {
	cache, err := os.UserCacheDir()
	if err != nil {
		return "./gaur-peers.json"
	}
	return filepath.Join(cache, "gaur-share", "peers.json")
}

func defaultClipboardSocket() string {
	cache, err := os.UserCacheDir()
	if err != nil {
		return filepath.Join(os.TempDir(), "gaur-share-clipboard.sock")
	}
	return filepath.Join(cache, "gaur-share", "clipboard.sock")
}

func loadSettingsFromConfig() (string, string) {
	path := defaultConfigFile()
	data, err := os.ReadFile(path)
	if err != nil {
		return "Lilac", "198.51.100.1:9876"
	}
	var conf struct {
		DeviceName   string `json:"device_name"`
		Name         string `json:"name"`
		Relay        string `json:"relay"`
		RelayAddress string `json:"relay_address"`
	}
	name := "Lilac"
	relay := "198.51.100.1:9876"
	if err := json.Unmarshal(data, &conf); err == nil {
		if strings.TrimSpace(conf.DeviceName) != "" {
			name = strings.TrimSpace(conf.DeviceName)
		} else if strings.TrimSpace(conf.Name) != "" {
			name = strings.TrimSpace(conf.Name)
		}
		if strings.TrimSpace(conf.Relay) != "" {
			relay = strings.TrimSpace(conf.Relay)
		} else if strings.TrimSpace(conf.RelayAddress) != "" {
			relay = strings.TrimSpace(conf.RelayAddress)
		}
	}
	return name, relay
}

// loadAllowPromptlessScreen reads the explicit screen-consent opt-in. Missing
// or malformed config fails closed to per-session confirmation.
func loadAllowPromptlessScreen() bool {
	data, err := os.ReadFile(defaultConfigFile())
	if err != nil {
		return false
	}
	var conf struct {
		Allow bool `json:"allow_promptless_screen"`
	}
	if err := json.Unmarshal(data, &conf); err != nil {
		return false
	}
	return conf.Allow
}

// loadClockSyncFromConfig reads the camera timing default. Only an explicit
// false opts out; missing or malformed config keeps the improved default.
func loadClockSyncFromConfig() bool {
	data, err := os.ReadFile(defaultConfigFile())
	if err != nil {
		return true
	}
	var conf struct {
		ClockSync *bool `json:"clock_sync"`
	}
	if err := json.Unmarshal(data, &conf); err != nil || conf.ClockSync == nil {
		return true
	}
	return *conf.ClockSync
}

// loadLinkSettings reads the off-tunnel route settings. The access key is kept
// out of the shared config struct's zero value so a missing key is
// distinguishable from an empty one.
func loadLinkSettings() (accessKey, relayLink string) {
	relayLink = "auto"
	if v := strings.TrimSpace(os.Getenv("GAURPN_ACCESS_KEY")); v != "" {
		accessKey = v
	}
	path := defaultConfigFile()
	data, err := os.ReadFile(path)
	if err != nil {
		return accessKey, relayLink
	}
	var conf struct {
		AccessKey    string `json:"access_key"`
		SSKey        string `json:"ss_key"`
		AccessKeyURL string `json:"access_key_url"`
		RelayLink    string `json:"relay_link"`
	}
	if err := json.Unmarshal(data, &conf); err != nil {
		return accessKey, relayLink
	}
	if accessKey == "" {
		for _, candidate := range []string{conf.AccessKey, conf.SSKey, conf.AccessKeyURL} {
			if strings.TrimSpace(candidate) != "" {
				accessKey = strings.TrimSpace(candidate)
				break
			}
		}
	}
	if strings.TrimSpace(conf.RelayLink) != "" {
		relayLink = strings.TrimSpace(conf.RelayLink)
	}
	return accessKey, relayLink
}

func loadToken(path string) (string, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		envToken := os.Getenv("GAURPN_CLUSTER_TOKEN")
		if envToken != "" {
			return strings.TrimSpace(envToken), nil
		}
		return "", fmt.Errorf("unable to read token from %s and GAURPN_CLUSTER_TOKEN not set: %w", path, err)
	}
	// A group- or world-readable cluster key hands the whole cluster to every
	// other local user, so refuse to start rather than use it.
	info, statErr := os.Stat(path)
	if statErr != nil {
		return "", fmt.Errorf("cannot verify permissions of token file %s: %w", path, statErr)
	}
	if perms := info.Mode().Perm(); perms&0o077 != 0 {
		return "", fmt.Errorf(
			"token file %s is exposed to other users (mode %04o); refusing to start. Fix with: chmod 600 %s",
			path, perms, path,
		)
	}
	return strings.TrimSpace(string(data)), nil
}

func generateDeviceID() string {
	home, err := os.UserHomeDir()
	if err == nil {
		idPath := filepath.Join(home, ".config", "gaur-share", "device.id")
		if data, err := os.ReadFile(idPath); err == nil {
			trimmed := strings.TrimSpace(string(data))
			if len(trimmed) > 0 {
				return trimmed
			}
		}
	}

	hostname, _ := os.Hostname()
	b := make([]byte, 4)
	_, _ = rand.Read(b)
	cleanHost := strings.ToLower(strings.ReplaceAll(hostname, " ", "-"))
	if cleanHost == "" {
		cleanHost = "desktop"
	}
	newID := fmt.Sprintf("%s-%x", cleanHost, b)

	if home, err := os.UserHomeDir(); err == nil {
		idDir := filepath.Join(home, ".config", "gaur-share")
		_ = os.MkdirAll(idDir, 0o755)
		_ = os.WriteFile(filepath.Join(idDir, "device.id"), []byte(newID), 0o644)
	}
	return newID
}

// setupLogFile points the standard logger at cfg.LogFile when one was given.
// The log carries device ids, file names, and transfer metadata, so it is
// owner-only. A log file that cannot be opened is ignored: the daemon must
// stay runnable with logs going to stderr.
func setupLogFile(cfg Config) {
	if cfg.LogFile == "" {
		return
	}
	if f, err := os.OpenFile(cfg.LogFile, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600); err == nil {
		// O_CREATE never tightens an existing file.
		_ = os.Chmod(cfg.LogFile, 0o600)
		log.SetOutput(f)
	}
}
