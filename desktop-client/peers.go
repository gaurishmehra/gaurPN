package main

import (
	"encoding/json"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"sync"
	"time"
)

// listDeadline bounds how long `gaur-share list` waits for the relay's peer
// list before giving up.
const listDeadline = 4 * time.Second

type peerFileEntry struct {
	ID       string `json:"id"`
	Name     string `json:"name"`
	Status   string `json:"status"`
	IsSelf   bool   `json:"is_self"`
	Battery  *int   `json:"battery,omitempty"`
	Charging *bool  `json:"charging,omitempty"`
}

// intPtr and boolPtr let the peers file distinguish "unknown" (nil, omitted)
// from a known zero value. A plain int/bool with omitempty would drop a real
// 0% battery or a "not charging" flag.
func intPtr(v int) *int    { return &v }
func boolPtr(v bool) *bool { return &v }

type peerStore struct {
	mu    sync.RWMutex
	peers []peerFileEntry
}

func (s *peerStore) set(peers []peerFileEntry) {
	s.mu.Lock()
	s.peers = append([]peerFileEntry(nil), peers...)
	s.mu.Unlock()
}

func (s *peerStore) snapshot() []peerFileEntry {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return append([]peerFileEntry(nil), s.peers...)
}

// writePeersFile publishes the current peer list for desktop shells to watch.
// It writes in place rather than via rename so QFileSystemWatcher keeps its
// inode watch and reacts to a single modify event.
//
// Failures are logged here rather than returned: the peers file is best-effort
// state for the desktop shell, the daemon must stay alive when it is
// unwritable, and every caller would otherwise repeat the same handling.
func writePeersFile(cfg Config, peers []peerFileEntry) {
	if cfg.PeersFile == "" {
		return
	}
	if peers == nil {
		peers = []peerFileEntry{}
	}
	payload := struct {
		Updated int64           `json:"updated"`
		Peers   []peerFileEntry `json:"peers"`
	}{Updated: time.Now().Unix(), Peers: peers}
	data, err := json.Marshal(payload)
	if err != nil {
		log.Printf("[PEERS] Could not serialize peer list for %s: %v", cfg.PeersFile, err)
		return
	}
	dir := filepath.Dir(cfg.PeersFile)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		log.Printf("[PEERS] Could not create directory for %s: %v", cfg.PeersFile, err)
		return
	}
	// The peer list names the user's other devices, so the directory and file
	// are owner-only. MkdirAll leaves an existing directory's mode alone, so
	// tighten it here — but never a world-writable shared directory such as
	// /tmp, which a user-specified -peers-file may point into.
	if info, err := os.Stat(dir); err == nil && info.IsDir() &&
		info.Mode().Perm()&0o002 == 0 && info.Mode().Perm()&0o077 != 0 {
		_ = os.Chmod(dir, 0o700)
	}
	f, err := os.OpenFile(cfg.PeersFile, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
	if err != nil {
		log.Printf("[PEERS] Could not open %s for writing: %v", cfg.PeersFile, err)
		return
	}
	// O_CREATE never tightens an existing file: a peers.json written 0644 by
	// an older build must become owner-only too.
	_ = os.Chmod(cfg.PeersFile, 0o600)
	if _, err := f.Write(data); err != nil {
		log.Printf("[PEERS] Could not write %s: %v", cfg.PeersFile, err)
	}
	if err := f.Close(); err != nil {
		log.Printf("[PEERS] Could not close %s: %v", cfg.PeersFile, err)
	}
}

type JSONPeer struct {
	ID     string `json:"id"`
	Name   string `json:"name"`
	Status string `json:"status"`
	IsSelf bool   `json:"is_self"`
}

// runList prints the cluster's online peers, as a table or as JSON. In JSON
// mode a failure prints a {"error": ...} object on stdout — scripts parse
// stdout, so an empty array must never mask a failure — and the returned
// error is the caller's cue to print it to stderr and exit non-zero.
func runList(cfg Config, asJSON bool) error {
	token, err := loadToken(cfg.TokenFile)
	if err != nil {
		return listFailure(asJSON, err)
	}
	relayToken, _ := DeriveSubKeys(token)

	// Discovery must not reuse the daemon's device ID: the relay replaces an
	// existing peer with the same ID, so a poll would evict the daemon.
	listCfg := cfg
	listCfg.DeviceID = fmt.Sprintf("list-%d", os.Getpid())

	conn, err := connectWS(listCfg, relayToken)
	if err != nil {
		return listFailure(asJSON, fmt.Errorf("Unable to connect to relay at %s: %w", cfg.RelayAddr, err))
	}
	defer conn.Close()

	_ = conn.SetReadDeadline(time.Now().Add(listDeadline))
	for {
		_, msgBytes, err := conn.ReadMessage()
		if err != nil {
			return listFailure(asJSON, fmt.Errorf("Timeout or error waiting for peer list: %w", err))
		}

		var envelope map[string]interface{}
		if err := json.Unmarshal(msgBytes, &envelope); err != nil {
			continue
		}

		if envelopeString(envelope, "type") == "peers" {
			peersRaw, _ := envelope["peers"].([]interface{})
			if asJSON {
				out := make([]JSONPeer, 0)
				for _, p := range peersRaw {
					pMap, _ := p.(map[string]interface{})
					id, _ := pMap["id"].(string)
					name, _ := pMap["name"].(string)
					// Skip this command's own ephemeral list-<pid> connection;
					// every other entry is compared against the stable device
					// id, never the display name (two machines can share one).
					if id == listCfg.DeviceID {
						continue
					}
					isSelf := id == cfg.DeviceID
					out = append(out, JSONPeer{
						ID:     id,
						Name:   name,
						Status: "online",
						IsSelf: isSelf,
					})
				}
				jsonBytes, _ := json.Marshal(out)
				fmt.Println(string(jsonBytes))
				return nil
			}

			fmt.Println("\nONLINE CLUSTER DEVICES")
			fmt.Println("────────────────────────────────────────────────────────────────────────")
			fmt.Printf("%-24s %-28s %-12s\n", "DEVICE ID", "NAME", "STATUS")
			fmt.Println("────────────────────────────────────────────────────────────────────────")
			for _, p := range peersRaw {
				pMap, _ := p.(map[string]interface{})
				id, _ := pMap["id"].(string)
				name, _ := pMap["name"].(string)
				if id == listCfg.DeviceID {
					continue
				}
				isSelf := id == cfg.DeviceID
				status := "online"
				if isSelf {
					status = "online (this device)"
				}
				fmt.Printf("%-24s %-28s %-12s\n",
					singleLineDisplayName(id), singleLineDisplayName(name), status)
			}
			fmt.Println("────────────────────────────────────────────────────────────────────────")
			fmt.Println()
			return nil
		}
	}
}

// listFailure reports a failed list run. JSON mode gets a machine-readable
// {"error": ...} object on stdout so shell scripts can parse the failure;
// the returned error still reaches stderr and a non-zero exit via the caller.
func listFailure(asJSON bool, err error) error {
	if asJSON {
		payload, _ := json.Marshal(struct {
			Error string `json:"error"`
		}{Error: err.Error()})
		fmt.Println(string(payload))
	}
	return err
}
