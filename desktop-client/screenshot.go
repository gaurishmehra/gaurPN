package main

// Screen capture on request, for a trusted cluster device.
//
// The phone already serves this direction: `gaur-share screenshot <device>`
// asks a phone for its latest capture. This is the mirror, so the phone can ask
// the desktop. The trust boundary is the same one browse, fetch and command
// use: a device must be explicitly trusted, whatever the only-trusted toggle
// says. The picture leaves as an ordinary sealed file offer, so it inherits the
// end-to-end encryption, the resume logic and the offline mailbox from every
// other transfer. The relay never sees an image, only ciphertext.
//
// Nothing here reads a frame buffer or talks to a compositor protocol
// directly: a capture tool does that, and this file picks whichever one the
// session actually has.

import (
	"fmt"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"
)

const (
	// screenshotMaxBytes bounds what one capture may hand to the transfer
	// path. A 4K PNG is a few megabytes; anything past this is a tool
	// misbehaving, not a screenshot.
	screenshotMaxBytes = 32 << 20

	// screenshotCooldown is the per-device gap between captures. Each one
	// shells out and reads a full frame, so a loop must not be cheap.
	screenshotCooldown = 2 * time.Second
)

// pngMagic is the 8-byte PNG signature. A tool that writes an error page or an
// empty file must not be packaged as a screenshot.
var pngMagic = []byte{0x89, 'P', 'N', 'G', '\r', '\n', 0x1a, '\n'}

// captureBackend is one capture tool and how to point it at a destination path.
// Order matters: the first one present in PATH wins, most specific session
// first.
type captureBackend struct {
	name string
	argv func(dest string) []string
}

var captureBackends = []captureBackend{
	// Wayland. Writes the file and nothing else.
	{"grim", func(dest string) []string { return []string{"grim", dest} }},
	// X11 through ImageMagick.
	{"import", func(dest string) []string { return []string{"import", "-window", "root", dest} }},
	// GNOME on either session.
	{"gnome-screenshot", func(dest string) []string { return []string{"gnome-screenshot", "-f", dest} }},
	// KDE.
	{"spectacle", func(dest string) []string { return []string{"spectacle", "-b", "-n", "-o", dest} }},
	// A minimal X11 grabber, last because it is the most likely to be absent.
	{"scrot", func(dest string) []string { return []string{"scrot", dest} }},
}

// captureScreen is a seam so the request handler can be exercised without a
// display.
var captureScreen = captureScreenNow

// captureScreenNow grabs the current screen and returns PNG bytes plus the
// backend that produced them.
func captureScreenNow() ([]byte, string, error) {
	var attempted []string
	for _, backend := range captureBackends {
		path, err := exec.LookPath(backend.name)
		if err != nil {
			continue
		}
		attempted = append(attempted, backend.name)
		data, err := runCaptureBackend(path, backend.argv)
		if err != nil {
			continue
		}
		return data, backend.name, nil
	}
	if len(attempted) == 0 {
		return nil, "", fmt.Errorf("no screen capture tool installed (tried %s)", backendNames())
	}
	return nil, "", fmt.Errorf("screen capture failed with %s", strings.Join(attempted, ", "))
}

func runCaptureBackend(program string, argv func(string) []string) ([]byte, error) {
	dir, err := os.MkdirTemp("", "gaur-shot-")
	if err != nil {
		return nil, err
	}
	defer os.RemoveAll(dir)
	dest := filepath.Join(dir, "shot.png")

	args := argv(dest)[1:]
	cmd := exec.Command(program, args...)
	// A capture tool that opens a picker and waits would hang the handler.
	// The timeout is generous for a 4K grab and short enough to fail a
	// blocked interactive prompt.
	done := make(chan error, 1)
	if err := cmd.Start(); err != nil {
		return nil, err
	}
	go func() { done <- cmd.Wait() }()
	select {
	case err := <-done:
		if err != nil {
			return nil, err
		}
	case <-time.After(8 * time.Second):
		if cmd.Process != nil {
			_ = cmd.Process.Kill()
		}
		<-done
		return nil, fmt.Errorf("%s timed out", filepath.Base(program))
	}

	info, err := os.Stat(dest)
	if err != nil {
		return nil, err
	}
	if info.Size() == 0 || info.Size() > screenshotMaxBytes {
		return nil, fmt.Errorf("capture size %d is out of bounds", info.Size())
	}
	data, err := os.ReadFile(dest)
	if err != nil {
		return nil, err
	}
	if err := validatePNG(data); err != nil {
		return nil, err
	}
	return data, nil
}

// validatePNG rejects anything that is not a PNG of a plausible size.
func validatePNG(data []byte) error {
	if len(data) < len(pngMagic) {
		return fmt.Errorf("capture is %d bytes, too small for a PNG", len(data))
	}
	for i, want := range pngMagic {
		if data[i] != want {
			return fmt.Errorf("capture is not a PNG")
		}
	}
	if len(data) > screenshotMaxBytes {
		return fmt.Errorf("capture is %d bytes, past the limit", len(data))
	}
	return nil
}

func backendNames() string {
	names := make([]string, 0, len(captureBackends))
	for _, backend := range captureBackends {
		names = append(names, backend.name)
	}
	return strings.Join(names, ", ")
}

// screenshotLimiter is one capture per device per cooldown.
var screenshotLimiter = newCommandRateLimiter(screenshotCooldown)

// sendScreenshot is a seam: it hands a finished capture to the transfer path,
// which seals it and offers it to the requester like any other file.
var sendScreenshot = func(cfg Config, targetID, path string) error {
	return runSendV3(cfg, []string{targetID}, []string{path}, false, false)
}

// handleIncomingScreenshot answers a trusted device's request for a capture.
//
// The reply is an ordinary sealed file offer, so it uses the same encryption,
// resume and mailbox machinery as every other transfer: the requester can be
// mid-reconnect and still collect it.
func handleIncomingScreenshot(
	cfg Config,
	peerCryptoKey []byte,
	client *wsClient,
	inner map[string]interface{},
) {
	requestID := envelopeString(inner, "request_id")
	requesterID := envelopeString(inner, "requester_id")
	originID := envelopeString(inner, "origin_id")
	targetID := envelopeString(inner, "target_id")

	if !isRequestID(requestID) || requesterID == "" || targetID == "" || !isValidDeviceID(requesterID) {
		log.Printf("[SHOT] Dropped malformed screenshot request from %s", singleLineDisplayName(requesterID))
		return
	}
	if !isValidDeviceID(targetID) || (originID != "" && !isValidDeviceID(originID)) {
		declineRequest(peerCryptoKey, client, requesterID,
			peerLabel("", requesterID), requestID, "not_allowed")
		return
	}
	if targetID != cfg.DeviceID {
		log.Printf("[SHOT] Dropped screenshot request for %s, not this device (%s)",
			singleLineDisplayName(targetID), cfg.DeviceID)
		return
	}
	if requesterID == cfg.DeviceID || originID == cfg.DeviceID {
		log.Printf("[SHOT] Dropped self-addressed screenshot request %s", requestID)
		return
	}

	trustID := requesterID
	if originID != "" {
		trustID = originID
	}
	requesterName := singleLineDisplayName(envelopeString(inner, "requester_name"))
	if requesterName == "" {
		requesterName = singleLineDisplayName(requesterID)
	}
	requesterLabel := peerLabel(requesterName, trustID)

	// A screenshot is the whole screen, which is the most sensitive artifact
	// this desktop can produce. Same boundary as browse and command: an
	// explicit trust grant, regardless of the only-trusted toggle.
	if !isTrustedDevice(trustID) {
		declineRequest(peerCryptoKey, client, requesterID, requesterLabel, requestID, "not_allowed")
		log.Printf("[SHOT] declined %s from untrusted %s", requestID, requesterLabel)
		return
	}
	if replayGuard.Seen("screenshot:" + requestID) {
		return
	}
	if !screenshotLimiter.allow(trustID, time.Now()) {
		declineRequest(peerCryptoKey, client, requesterID, requesterLabel, requestID, "busy")
		return
	}

	png, backend, err := captureScreen()
	if err != nil {
		declineRequest(peerCryptoKey, client, requesterID, requesterLabel, requestID, "unsupported")
		log.Printf("[SHOT] capture failed for %s: %v", requesterLabel, err)
		return
	}
	if err := validatePNG(png); err != nil {
		declineRequest(peerCryptoKey, client, requesterID, requesterLabel, requestID, "unsupported")
		log.Printf("[SHOT] refusing a bad capture for %s: %v", requesterLabel, err)
		return
	}

	path, err := writeScreenshotTemp(png)
	if err != nil {
		declineRequest(peerCryptoKey, client, requesterID, requesterLabel, requestID, "declined")
		log.Printf("[SHOT] could not stage the capture for %s: %v", requesterLabel, err)
		return
	}
	defer os.Remove(path)

	if err := sendScreenshot(cfg, requesterID, path); err != nil {
		declineRequest(peerCryptoKey, client, requesterID, requesterLabel, requestID, "declined")
		log.Printf("[SHOT] could not send the capture to %s: %v", requesterLabel, err)
		return
	}
	// The size and the backend are the diagnosis; the image itself never
	// reaches a log.
	log.Printf("[SHOT] sent %d KiB from %s to %s", len(png)/1024, backend, requesterLabel)
}

// writeScreenshotTemp stages the capture under a name that sorts and reads
// clearly in the receiver's Downloads folder.
func writeScreenshotTemp(png []byte) (string, error) {
	dir, err := os.MkdirTemp("", "gaur-shot-out-")
	if err != nil {
		return "", err
	}
	path := filepath.Join(dir, fmt.Sprintf("screenshot-%s.png",
		time.Now().Format("20060102-150405")))
	if err := os.WriteFile(path, png, 0o600); err != nil {
		_ = os.RemoveAll(dir)
		return "", err
	}
	return path, nil
}
