package main

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/url"
	"os"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

const (
	// ChunkSize is the plaintext chunk size. 1 MiB keeps per-chunk overhead
	// low without holding a large buffer per worker.
	ChunkSize = 1 << 20
	// MaxChunkSize is the relay's hard limit on a ciphertext chunk.
	MaxChunkSize = 4 << 20
	// ChunkConcurrency bounds parallel uploads and downloads.
	ChunkConcurrency = 4

	downloadRetries = 30
)

// proxyFreeTransport is a clone of http.DefaultTransport with Proxy disabled.
// DefaultTransport honors HTTP_PROXY/http_proxy, and relay requests carry the
// derived relay token in X-Gaur-Token plus the capability tag in the URL — they
// must never be routed through a configured proxy, off the tunnel and off the
// access-key link. The clone leaves the shared default untouched.
var proxyFreeTransport = func() *http.Transport {
	t := http.DefaultTransport.(*http.Transport).Clone()
	t.Proxy = nil
	return t
}()

// chunkHTTPClient is the client for every chunk and transfer-metadata request.
// http.DefaultClient has no timeout, so a relay that accepts a connection and
// then black-holes the response would park a worker forever. 60 seconds covers
// a slow-tunnel 4 MiB PUT while bounding a hang. Package var so tests can
// substitute a short timeout.
var chunkHTTPClient = &http.Client{Timeout: 60 * time.Second, Transport: proxyFreeTransport}

// pipeHTTPClient carries the long-lived /pipe streams (the legacy v1 receive
// path). A pipe can legitimately stream for minutes, so unlike chunk calls it
// has no total client timeout; the bound comes from the request context, which
// the receive path arms with a size-scaled deadline and the daemon cancels when
// a transfer is superseded. It shares the proxy-free transport so pipe traffic
// never honors proxy environment variables either.
var pipeHTTPClient = &http.Client{Transport: proxyFreeTransport}

// ReceiveState is the durable resume bitmap for one incoming transfer. It is
// written next to the .part file so a killed daemon can pick up where it left
// off without re-downloading verified chunks.
type ReceiveState struct {
	TransferID string `json:"transfer_id"`
	FileHash   string `json:"file_hash"`
	FileSize   int64  `json:"file_size"`
	ChunkSize  int    `json:"chunk_size"`
	ChunkCount int    `json:"chunk_count"`
	Have       []int  `json:"have"`

	mu         sync.Mutex
	dirty      bool
	dirtyCount int
	last       time.Time
}

func LoadReceiveState(path, transferID, fileHash string) (*ReceiveState, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var state ReceiveState
	if err := json.Unmarshal(data, &state); err != nil {
		return nil, err
	}
	if state.TransferID != transferID || state.FileHash != fileHash {
		return nil, fmt.Errorf("resume state does not match transfer")
	}
	if state.ChunkCount <= 0 || state.ChunkSize <= 0 || state.FileSize < 0 {
		return nil, fmt.Errorf("resume state is invalid")
	}
	seen := make(map[int]bool, len(state.Have))
	clean := state.Have[:0]
	for _, idx := range state.Have {
		if idx >= 0 && idx < state.ChunkCount && !seen[idx] {
			seen[idx] = true
			clean = append(clean, idx)
		}
	}
	sort.Ints(clean)
	state.Have = clean
	return &state, nil
}

func NewReceiveState(transferID, fileHash string, fileSize int64, chunkSize, chunkCount int) *ReceiveState {
	return &ReceiveState{
		TransferID: transferID,
		FileHash:   fileHash,
		FileSize:   fileSize,
		ChunkSize:  chunkSize,
		ChunkCount: chunkCount,
		Have:       make([]int, 0, chunkCount),
	}
}

func (s *ReceiveState) Has(index int) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, idx := range s.Have {
		if idx == index {
			return true
		}
	}
	return false
}

// Snapshot returns a copy of the resume bitmap. Callers must not mutate Have
// directly while a download worker may be appending to it.
func (s *ReceiveState) Snapshot() []int {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]int, len(s.Have))
	copy(out, s.Have)
	sort.Ints(out)
	return out
}

func (s *ReceiveState) Missing(chunkCount int) []int {
	s.mu.Lock()
	defer s.mu.Unlock()
	seen := make(map[int]bool, len(s.Have))
	for _, idx := range s.Have {
		seen[idx] = true
	}
	missing := make([]int, 0, chunkCount-len(s.Have))
	for i := 0; i < chunkCount; i++ {
		if !seen[i] {
			missing = append(missing, i)
		}
	}
	return missing
}

// MarkHave records a verified chunk and periodically flushes the bitmap. The
// throttle keeps a fast transfer from fsyncing once per megabyte.
func (s *ReceiveState) MarkHave(index int, path string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, idx := range s.Have {
		if idx == index {
			return
		}
	}
	s.Have = append(s.Have, index)
	s.dirty = true
	s.dirtyCount++
	// Persist every 8 chunks or every second, whichever comes first. The
	// chunk threshold keeps a short-lived transfer from losing its bitmap
	// before the first time-based flush.
	if s.dirtyCount >= 8 || time.Since(s.last) >= time.Second {
		s.saveLocked(path)
		s.dirtyCount = 0
	}
}

func (s *ReceiveState) Save(path string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.saveLocked(path)
}

func (s *ReceiveState) saveLocked(path string) {
	sort.Ints(s.Have)
	payload, err := json.Marshal(struct {
		TransferID string `json:"transfer_id"`
		FileHash   string `json:"file_hash"`
		FileSize   int64  `json:"file_size"`
		ChunkSize  int    `json:"chunk_size"`
		ChunkCount int    `json:"chunk_count"`
		Have       []int  `json:"have"`
	}{
		TransferID: s.TransferID,
		FileHash:   s.FileHash,
		FileSize:   s.FileSize,
		ChunkSize:  s.ChunkSize,
		ChunkCount: s.ChunkCount,
		Have:       s.Have,
	})
	if err != nil {
		return
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, payload, 0o600); err != nil {
		return
	}
	if err := os.Rename(tmp, path); err != nil {
		_ = os.Remove(tmp)
		return
	}
	s.dirty = false
	s.last = time.Now()
}

func chunkLength(index int, fileSize int64) int {
	offset := int64(index) * ChunkSize
	remaining := fileSize - offset
	if remaining <= 0 {
		return 0
	}
	if remaining > ChunkSize {
		return ChunkSize
	}
	return int(remaining)
}

// ChunkAuth bundles the credentials chunk endpoints need: the derived relay
// token (sent as X-Gaur-Token) plus the device id and per-transfer capability
// tag the relay's chunk-ownership check requires. The cap is
// hex(HMAC-SHA256(K_peer, "gaur-cap-v1:"+transferID+":"+sessionID)) and is
// identical on sender and receiver because both hold K_peer.
type ChunkAuth struct {
	RelayToken string
	DeviceID   string
	PeerKey    []byte
}

func (a ChunkAuth) capTag(transferID, sessionID string) string {
	mac := hmac.New(sha256.New, a.PeerKey)
	mac.Write([]byte("gaur-cap-v1:" + transferID + ":" + sessionID))
	return hex.EncodeToString(mac.Sum(nil))
}

// authQuery returns the relay ownership params for a chunk endpoint URL.
func (a ChunkAuth) authQuery(transferID, sessionID string) string {
	v := url.Values{}
	v.Set("device_id", a.DeviceID)
	v.Set("cap", a.capTag(transferID, sessionID))
	return v.Encode()
}

// chunkBaseEntry pins the authority chunk HTTP requests dial for one relay
// address. It is keyed by that address because a process may talk to more
// than one relay in its life (a test fixture, a reconfigured daemon), and an
// unkeyed memo would keep pointing at a socket that has since closed.
type chunkBaseEntry struct {
	relayAddr string
	dialAddr  string
}

// chunkBase holds the resolved authority for the current relay address, or nil
// when it must be recomputed. It is cleared whenever the relay link is torn
// down, because the link's loopback port dies with it.
var chunkBase atomic.Pointer[chunkBaseEntry]

// chunkBaseAddr is the host:port chunk requests must use. It is the same
// authority the WebSocket uses: off-tunnel that is the link's loopback
// address, not the relay address. Dialling cfg.RelayAddr directly works only
// while the VPN carries it, so a VPN-less desktop could open the link,
// register, accept a transfer, and then time out on the first chunk, which
// reads exactly like a stalled send.
//
// A loopback relay address is already dialable, so it is used as-is and the
// route logic is skipped: the link exists to reach an address that is not
// routable, and asking it to carry loopback would only add a hop.
func chunkBaseAddr(cfg Config) string {
	relayAddr := cfg.RelayAddr
	if entry := chunkBase.Load(); entry != nil && entry.relayAddr == relayAddr {
		return entry.dialAddr
	}
	dialAddr := relayAddr
	if !chunkHostIsLoopback(relayAddr) {
		if resolved, err := ensureRelayAddr(cfg); err == nil && resolved != "" {
			dialAddr = resolved
		}
	}
	chunkBase.Store(&chunkBaseEntry{relayAddr: relayAddr, dialAddr: dialAddr})
	return dialAddr
}

// chunkHostIsLoopback adapts the shared loopback check to a host:port pair.
// An address that will not split is checked whole, so a bare host still works.
func chunkHostIsLoopback(hostPort string) bool {
	if host, _, err := net.SplitHostPort(hostPort); err == nil {
		return isLoopbackHost(host)
	}
	return isLoopbackHost(strings.Trim(hostPort, "[]"))
}

func chunkEndpoint(cfg Config, auth ChunkAuth, transferID, sessionID string, index int) string {
	return fmt.Sprintf("http://%s/chunk?transfer_id=%s&session_id=%s&index=%d&%s",
		chunkBaseAddr(cfg), url.QueryEscape(transferID), url.QueryEscape(sessionID), index,
		auth.authQuery(transferID, sessionID))
}

func putChunk(cfg Config, auth ChunkAuth, transferID, sessionID string, index int, data []byte) error {
	req, err := http.NewRequest(http.MethodPut, chunkEndpoint(cfg, auth, transferID, sessionID, index), bytes.NewReader(data))
	if err != nil {
		return err
	}
	req.Header.Set("X-Gaur-Token", auth.RelayToken)
	req.Header.Set("Content-Type", "application/octet-stream")
	resp, err := chunkHTTPClient.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
		return fmt.Errorf("relay returned HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(body)))
	}
	return nil
}

func getChunk(cfg Config, auth ChunkAuth, transferID, sessionID string, index int) ([]byte, bool, error) {
	req, err := http.NewRequest(http.MethodGet, chunkEndpoint(cfg, auth, transferID, sessionID, index), nil)
	if err != nil {
		return nil, false, err
	}
	req.Header.Set("X-Gaur-Token", auth.RelayToken)
	resp, err := chunkHTTPClient.Do(req)
	if err != nil {
		return nil, false, err
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusNotFound {
		return nil, false, nil
	}
	if resp.StatusCode != http.StatusOK {
		return nil, false, fmt.Errorf("relay returned HTTP %d", resp.StatusCode)
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, MaxChunkSize+1))
	if err != nil {
		return nil, false, err
	}
	if len(data) > MaxChunkSize {
		return nil, false, fmt.Errorf("chunk %d exceeds relay limit", index)
	}
	return data, true, nil
}

func fetchChunkWithRetry(ctx context.Context, cfg Config, auth ChunkAuth, transferID, sessionID string, index int) ([]byte, error) {
	backoff := 100 * time.Millisecond
	var lastErr error
	for attempt := 0; attempt < downloadRetries; attempt++ {
		data, ok, err := getChunk(cfg, auth, transferID, sessionID, index)
		if err == nil && ok {
			return data, nil
		}
		if err != nil {
			lastErr = err
		} else {
			lastErr = fmt.Errorf("chunk %d not uploaded yet", index)
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(backoff):
		}
		if backoff < 2*time.Second {
			backoff *= 2
		}
	}
	return nil, lastErr
}

func deleteTransfer(cfg Config, auth ChunkAuth, transferID, sessionID string) {
	endpoint := fmt.Sprintf("http://%s/transfer?transfer_id=%s&session_id=%s&%s",
		chunkBaseAddr(cfg), url.QueryEscape(transferID), url.QueryEscape(sessionID),
		auth.authQuery(transferID, sessionID))
	req, err := http.NewRequest(http.MethodDelete, endpoint, nil)
	if err != nil {
		return
	}
	req.Header.Set("X-Gaur-Token", auth.RelayToken)
	resp, err := chunkHTTPClient.Do(req)
	if err == nil {
		_ = resp.Body.Close()
	}
}

// chunkStatusBackoff is the delay between fetchChunkStatus retries. Package
// var so tests can shrink it.
var chunkStatusBackoff = 500 * time.Millisecond

// fetchChunkStatus asks the relay which chunk indices are already staged
// (sender-side resume). Returns nil on error → caller uploads everything.
func fetchChunkStatus(cfg Config, auth ChunkAuth, transferID, sessionID string, count int) []int {
	endpoint := fmt.Sprintf("http://%s/chunk/status?transfer_id=%s&session_id=%s&count=%d&%s",
		chunkBaseAddr(cfg), url.QueryEscape(transferID), url.QueryEscape(sessionID), count,
		auth.authQuery(transferID, sessionID))
	var lastErr error
	for attempt := 0; attempt < 3; attempt++ {
		if attempt > 0 {
			time.Sleep(chunkStatusBackoff)
		}
		req, err := http.NewRequest(http.MethodGet, endpoint, nil)
		if err != nil {
			return nil
		}
		req.Header.Set("X-Gaur-Token", auth.RelayToken)
		resp, err := chunkHTTPClient.Do(req)
		if err != nil {
			lastErr = err
			continue
		}
		body, readErr := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			lastErr = fmt.Errorf("relay returned HTTP %d", resp.StatusCode)
			continue
		}
		if readErr != nil {
			lastErr = readErr
			continue
		}
		var payload struct {
			Present []int `json:"present"`
		}
		if err := json.Unmarshal(body, &payload); err != nil {
			lastErr = err
			continue
		}
		// The reply is metadata, not trust: drop anything out of range.
		present := make([]int, 0, len(payload.Present))
		for _, idx := range payload.Present {
			if idx >= 0 && idx < count {
				present = append(present, idx)
			}
		}
		sort.Ints(present)
		return present
	}
	log.Printf("[SEND] Chunk status for %s unavailable: %v; uploading all chunks", transferID, lastErr)
	return nil
}

// uploadChunks reads the file at arbitrary offsets and pushes only the chunks
// the receiver does not already have. Positional reads make the worker pool
// safe without a shared file cursor.
func uploadChunks(cfg Config, auth ChunkAuth, transferID, sessionID string, digest *FileDigest, aesKey []byte, missing []int, path string, onProgress func(done, total int64)) error {
	if len(missing) == 0 {
		return nil
	}
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer f.Close()

	var total int64
	for _, idx := range missing {
		total += int64(chunkLength(idx, digest.Size))
	}
	var done atomic.Int64

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	errCh := make(chan error, 1)
	fail := func(err error) {
		select {
		case errCh <- err:
		default:
		}
		cancel()
	}

	sem := make(chan struct{}, ChunkConcurrency)
	var wg sync.WaitGroup
	for _, idx := range missing {
		idx := idx
		wg.Add(1)
		go func() {
			defer wg.Done()
			select {
			case sem <- struct{}{}:
			case <-ctx.Done():
				return
			}
			defer func() { <-sem }()

			length := chunkLength(idx, digest.Size)
			plain := make([]byte, length)
			readN, readErr := f.ReadAt(plain, int64(idx)*ChunkSize)
			if readErr != nil && readErr != io.EOF {
				fail(fmt.Errorf("read chunk %d: %w", idx, readErr))
				return
			}
			if readN != length {
				fail(fmt.Errorf("read chunk %d: got %d bytes, want %d", idx, readN, length))
				return
			}
			if got := Sha256Hex(plain); got != digest.ChunkHashes[idx] {
				fail(fmt.Errorf("chunk %d hash mismatch before upload", idx))
				return
			}
			nonce := ChunkNonce(idx)
			aad := ChunkAAD(transferID, sessionID, idx, digest.ChunkCount, digest.Size)
			ciphertext, err := EncryptChunkAAD(aesKey, nonce, plain, aad)
			if err != nil {
				fail(fmt.Errorf("encrypt chunk %d: %w", idx, err))
				return
			}
			if err := putChunk(cfg, auth, transferID, sessionID, idx, ciphertext); err != nil {
				fail(fmt.Errorf("upload chunk %d: %w", idx, err))
				return
			}
			n := done.Add(int64(length))
			if onProgress != nil {
				onProgress(n, total)
			}
		}()
	}
	wg.Wait()
	select {
	case err := <-errCh:
		return err
	default:
		return nil
	}
}

func downloadChunks(ctx context.Context, cfg Config, auth ChunkAuth, transferID, sessionID string, digest *FileDigest, aesKey []byte, missing []int, partPath string, state *ReceiveState, statePath string, onProgress func(done, total int64)) error {
	if len(missing) == 0 {
		return nil
	}
	f, err := os.OpenFile(partPath, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return err
	}
	defer f.Close()
	// O_CREATE never tightens an existing file: a .part staged 0644 by an
	// older build must not keep leaking the plaintext while it resumes.
	_ = os.Chmod(partPath, 0o600)

	var total int64
	for _, idx := range missing {
		total += int64(chunkLength(idx, digest.Size))
	}
	var done atomic.Int64

	dlCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	errCh := make(chan error, 1)
	fail := func(err error) {
		select {
		case errCh <- err:
		default:
		}
		cancel()
	}

	sem := make(chan struct{}, ChunkConcurrency)
	var wg sync.WaitGroup
	for _, idx := range missing {
		idx := idx
		wg.Add(1)
		go func() {
			defer wg.Done()
			select {
			case sem <- struct{}{}:
			case <-dlCtx.Done():
				return
			}
			defer func() { <-sem }()

			ciphertext, err := fetchChunkWithRetry(dlCtx, cfg, auth, transferID, sessionID, idx)
			if err != nil {
				fail(err)
				return
			}
			nonce := ChunkNonce(idx)
			aad := ChunkAAD(transferID, sessionID, idx, digest.ChunkCount, digest.Size)
			plain, err := DecryptChunkAAD(aesKey, nonce, ciphertext, aad)
			if err != nil {
				fail(fmt.Errorf("chunk %d failed authentication: %w", idx, err))
				return
			}
			length := chunkLength(idx, digest.Size)
			if len(plain) != length {
				fail(fmt.Errorf("chunk %d length = %d, want %d", idx, len(plain), length))
				return
			}
			if got := Sha256Hex(plain); got != digest.ChunkHashes[idx] {
				fail(fmt.Errorf("chunk %d content hash mismatch", idx))
				return
			}
			written, writeErr := f.WriteAt(plain, int64(idx)*ChunkSize)
			if writeErr != nil {
				fail(fmt.Errorf("write chunk %d: %w", idx, writeErr))
				return
			}
			if written != length {
				fail(fmt.Errorf("write chunk %d: wrote %d bytes, want %d", idx, written, length))
				return
			}
			state.MarkHave(idx, statePath)
			n := done.Add(int64(length))
			if onProgress != nil {
				onProgress(n, total)
			}
		}()
	}
	wg.Wait()
	select {
	case err := <-errCh:
		return err
	default:
	}
	if ctx.Err() != nil {
		return ctx.Err()
	}
	return nil
}

func VerifyFileHash(path, expected string) (bool, error) {
	f, err := os.Open(path)
	if err != nil {
		return false, err
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return false, err
	}
	return hex.EncodeToString(h.Sum(nil)) == expected, nil
}
