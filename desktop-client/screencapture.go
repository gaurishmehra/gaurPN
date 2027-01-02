package main

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"sync"
	"time"
)

// annexBReader splits a byte stream into NAL units without loading the stream.
// pending contains the next start code and any read-ahead bytes after it, so
// fragmented reads cannot change the NAL boundaries or discard input.
type annexBReader struct {
	r       *bufio.Reader
	pending []byte
	started bool
}

func newAnnexBReader(r io.Reader) *annexBReader {
	return &annexBReader{r: bufio.NewReaderSize(r, 64*1024)}
}

func startCodeLength(b []byte) int {
	if len(b) >= 4 && b[0] == 0 && b[1] == 0 && b[2] == 0 && b[3] == 1 {
		return 4
	}
	if len(b) >= 3 && b[0] == 0 && b[1] == 0 && b[2] == 1 {
		return 3
	}
	return 0
}

// nextNAL returns one complete NAL unit, including its start code. io.EOF is
// returned once with the final unit and again on the following call.
func (a *annexBReader) nextNAL() ([]byte, error) {
	nal := append([]byte(nil), a.pending...)
	a.pending = nil
	search := 0
	if len(nal) > 0 {
		sc := startCodeLength(nal)
		if sc == 0 {
			return nil, fmt.Errorf("missing Annex-B start code")
		}
		search = sc
		a.started = true
	} else if !a.started {
		for len(nal) < 4 {
			b, err := a.r.ReadByte()
			if err != nil {
				return nil, err
			}
			nal = append(nal, b)
		}
		sc := startCodeLength(nal)
		if sc == 0 {
			return nil, fmt.Errorf("missing Annex-B start code")
		}
		search = sc
		a.started = true
	}

	for {
		// Three bytes are enough to recognize a start code. Checking the
		// four-byte form first distinguishes 00 00 00 01 from a three-byte
		// code beginning at its second zero.
		for search+3 <= len(nal) {
			remaining := nal[search:]
			if len(remaining) == 3 && remaining[0] == 0 && remaining[1] == 0 && remaining[2] == 0 {
				// A fourth byte may turn this into 00 00 00 01. Do
				// not advance past the possible four-byte prefix.
				break
			}
			if sc := startCodeLength(remaining); sc > 0 {
				a.pending = append([]byte(nil), remaining...)
				return nal[:search], nil
			}
			search++
		}
		b, err := a.r.ReadByte()
		if err != nil {
			if err == io.EOF && len(nal) > 0 {
				return nal, io.EOF
			}
			return nil, err
		}
		nal = append(nal, b)
	}
}

// accessUnitReader groups NAL units into decoder-ready access units. Parameter
// sets are emitted first as CSD; later parameter sets stay with their access
// unit so an in-band encoder restart remains decodable.
type accessUnitReader struct {
	r       *annexBReader
	csd     []byte
	current []byte
	hasVCL  bool
	seenVCL bool
}

func newAccessUnitReader(r io.Reader) *accessUnitReader {
	return &accessUnitReader{r: newAnnexBReader(r)}
}

func nalTypeAndFirstSlice(nal []byte) (int, bool) {
	sc := startCodeLength(nal)
	if sc == 0 || len(nal) < sc+3 {
		return -1, false
	}
	return int((nal[sc] >> 1) & 0x3f), (nal[sc+2] & 0x80) != 0
}

func isVCLNal(typ int) bool       { return typ >= 0 && typ <= 31 }
func isParameterNal(typ int) bool { return typ >= 32 && typ <= 34 }

func (a *accessUnitReader) next() ([]byte, error) {
	for {
		nal, err := a.r.nextNAL()
		if len(nal) > 0 {
			typ, firstSlice := nalTypeAndFirstSlice(nal)
			switch {
			case !a.seenVCL && isParameterNal(typ):
				a.csd = append(a.csd, nal...)
			case isVCLNal(typ) && firstSlice && len(a.csd) > 0:
				out := a.csd
				a.csd = nil
				a.current = append(a.current, nal...)
				a.hasVCL = true
				a.seenVCL = true
				return out, nil
			case isVCLNal(typ) && firstSlice && a.hasVCL:
				out := a.current
				a.current = append([]byte(nil), nal...)
				a.hasVCL = true
				return out, nil
			case isVCLNal(typ) && firstSlice:
				a.current = append(a.current, nal...)
				a.hasVCL = true
				a.seenVCL = true
			default:
				a.current = append(a.current, nal...)
			}
		}
		if err != nil {
			if err == io.EOF {
				if len(a.csd) > 0 {
					out := a.csd
					a.csd = nil
					return out, nil
				}
				if len(a.current) > 0 {
					out := a.current
					a.current = nil
					a.hasVCL = false
					return out, nil
				}
			}
			return nil, err
		}
	}
}

// writeScreenFrames seals complete access units with fresh nonces and sequential
// indices. It returns on a clean EOF or the first transport/protocol error.
func writeScreenFrames(ctx context.Context, w io.Writer, r *accessUnitReader, key []byte, sessionID string) error {
	return writeScreenFramesWithStarted(ctx, w, r, key, sessionID, nil)
}

func writeScreenFramesWithStarted(ctx context.Context, w io.Writer, r *accessUnitReader, key []byte, sessionID string, started func()) error {
	var startedOnce sync.Once
	for index := int64(0); ; index++ {
		if err := ctx.Err(); err != nil {
			return err
		}
		frame, err := r.next()
		if err == io.EOF {
			return nil
		}
		if err != nil {
			return err
		}
		nonce, err := RandomBytes(camNonceSize)
		if err != nil {
			return err
		}
		record, err := sealLiveFrame(key, nonce, frame, sessionID, index, screenProfile.aadPrefix)
		if err != nil {
			return err
		}
		if _, err := w.Write(record); err != nil {
			return err
		}
		if started != nil {
			startedOnce.Do(started)
		}
	}
}

// screenCapture owns one ffmpeg encoder and the grim producer feeding it.
type screenCapture struct {
	cmd       *exec.Cmd
	stdin     io.WriteCloser
	Stdout    io.ReadCloser
	done      chan error
	closeOnce sync.Once
}

// startScreenCapture captures the Wayland output at 5 fps and encodes 720p
// HEVC with a one-second IDR cadence. CommandContext kills ffmpeg on cancel;
// each grim invocation is short-lived and needs no separate process group.
func startScreenCapture(ctx context.Context) (*screenCapture, error) {
	cmd := exec.CommandContext(ctx, "ffmpeg",
		"-hide_banner", "-loglevel", "error",
		"-f", "image2pipe", "-c:v", "ppm", "-framerate", "5", "-i", "pipe:0",
		"-vf", "scale=1280:720:force_original_aspect_ratio=decrease,pad=1280:720:(ow-iw)/2:(oh-ih)/2:color=black",
		"-c:v", "libx265", "-preset", "ultrafast", "-tune", "zerolatency",
		"-x265-params", "keyint=5:min-keyint=5:scenecut=0",
		"-pix_fmt", "yuv420p", "-f", "hevc", "pipe:1",
	)
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return nil, err
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return nil, err
	}
	cmd.Stderr = os.Stderr
	if err := cmd.Start(); err != nil {
		return nil, err
	}
	c := &screenCapture{cmd: cmd, stdin: stdin, Stdout: stdout, done: make(chan error, 1)}
	go func() { c.done <- cmd.Wait() }()
	go c.produce(ctx)
	return c, nil
}

func (c *screenCapture) produce(ctx context.Context) {
	ticker := time.NewTicker(200 * time.Millisecond)
	defer ticker.Stop()
	capture := func() bool {
		frame, err := exec.CommandContext(ctx, "grim", "-t", "ppm", "-").Output()
		if err != nil {
			_ = c.stdin.Close()
			return false
		}
		if _, err := c.stdin.Write(frame); err != nil {
			return false
		}
		return true
	}
	if !capture() {
		return
	}
	for {
		select {
		case <-ctx.Done():
			_ = c.stdin.Close()
			return
		case <-ticker.C:
			if !capture() {
				return
			}
		}
	}
}

func (c *screenCapture) Close() {
	c.closeOnce.Do(func() {
		_ = c.stdin.Close()
		<-c.done
	})
}

// runScreenSender captures this desktop and POSTs sealed screen-profile frames
// to the Android receiver. The request id determines both the pipe and key.
func runScreenSender(ctx context.Context, cfg Config, peerCryptoKey []byte, requestID string) error {
	return runScreenSenderWithStarted(ctx, cfg, peerCryptoKey, requestID, nil)
}

// runScreenSenderWithStarted is runScreenSender with a notification fired
// after the first sealed frame is written. The relay holds the sender's HTTP
// response until the receiver drains the pipe, so waiting for Do() would mark
// a stream started only after it had already ended.
func runScreenSenderWithStarted(ctx context.Context, cfg Config, peerCryptoKey []byte, requestID string, started func()) error {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	sessionID := deriveLiveSessionID(peerCryptoKey, requestID, screenProfile.sessionDomain)
	frameKey := liveFrameKey(peerCryptoKey, sessionID, screenProfile.keyDomain)
	token, err := loadToken(cfg.TokenFile)
	if err != nil {
		return err
	}
	relayToken, _ := DeriveSubKeys(token)
	capture, err := startScreenCapture(ctx)
	if err != nil {
		return err
	}
	defer capture.Close()

	pr, pw := io.Pipe()
	go func() {
		_ = pw.CloseWithError(writeScreenFramesWithStarted(ctx, pw, newAccessUnitReader(capture.Stdout), frameKey, sessionID, started))
	}()
	url := fmt.Sprintf("http://%s/pipe?transfer_id=%s&role=sender&flush=1", chunkBaseAddr(cfg), sessionID)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, pr)
	if err != nil {
		return err
	}
	req.Header.Set("X-Gaur-Token", relayToken)
	resp, err := camStreamClient.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
		return fmt.Errorf("relay returned HTTP %d: %s", resp.StatusCode, string(body))
	}
	_, err = io.Copy(io.Discard, resp.Body)
	return err
}
