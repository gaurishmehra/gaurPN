package main

import (
	"encoding/json"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"
)

// pairTokenPattern is the shape `gaur-relay -init` produces: 32 random bytes
// hex-encoded. Pairing is the one command allowed to replace the cluster key,
// so it has to refuse anything that is not unmistakably that key — a
// mistyped or truncated URI must fail loudly rather than silently destroy a
// working cluster. Measured: `pair "gaur://pair?token=garbage"` accepted the
// token and cut the cluster off, because nothing checked the shape.
var pairTokenPattern = regexp.MustCompile(`^[0-9a-f]{64}$`)

// runPair consumes a gaur://pair URI printed by `gaur-relay -init`. The token
// goes to the 0600 key file, never into config.json or logs.
func runPair(cfg Config, uri string) error {
	u, err := url.Parse(strings.TrimSpace(uri))
	if err != nil {
		return fmt.Errorf("invalid pairing URI: %w", err)
	}
	if u.Scheme != "gaur" || u.Host != "pair" {
		return fmt.Errorf("not a gaur://pair URI")
	}
	q := u.Query()
	token := strings.TrimSpace(q.Get("token"))
	if token == "" {
		return fmt.Errorf("pairing URI has no token")
	}
	if !pairTokenPattern.MatchString(token) {
		return fmt.Errorf(
			"pairing token is not a cluster key (want 64 lowercase hex characters); refusing to overwrite the existing one")
	}
	relay := strings.TrimSpace(q.Get("relay"))

	if dir := filepath.Dir(cfg.TokenFile); dir != "" && dir != "." {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			return err
		}
	}
	if err := os.WriteFile(cfg.TokenFile, []byte(token+"\n"), 0o600); err != nil {
		return err
	}
	_ = os.Chmod(cfg.TokenFile, 0o600)

	confPath := defaultConfigFile()
	// Read the config as a bag of fields, not a struct. Pairing owns exactly
	// two of them (relay_address, and clearing cluster_token); everything else
	// — an access key, a relay-link mode, a browse root — belongs to other
	// commands and must survive. Rewriting from a struct dropped every unknown
	// field, which is how pairing erased a configured access key and cut the
	// desktop off the relay.
	conf := map[string]interface{}{}
	if data, err := os.ReadFile(confPath); err == nil {
		_ = json.Unmarshal(data, &conf)
	}
	if relay != "" {
		conf["relay_address"] = relay
	}
	// The token belongs in the key file, not in a config that users may copy
	// around or paste into an issue.
	delete(conf, "cluster_token")

	data, err := json.MarshalIndent(conf, "", "  ")
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(confPath), 0o700); err != nil {
		return err
	}
	if err := os.WriteFile(confPath, append(data, '\n'), 0o600); err != nil {
		return err
	}
	_ = os.Chmod(confPath, 0o600)

	fmt.Printf("Paired with relay %s\n", conf["relay_address"])
	fmt.Printf("Token written to %s (mode 0600)\n", cfg.TokenFile)
	return nil
}
