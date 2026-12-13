package main

// `gaur-share pending <device-id>`: what the relay is still holding for a
// device that was not online when you sent to it.
//
// Queueing is only usable if you can tell whether the queue is still there.
// The relay answers with routing metadata alone (count, bytes, expiry), which
// is all it can know: it never had the key.

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"time"
)

// mailboxStatus mirrors the relay's /mailbox reply.
type mailboxStatus struct {
	Target          string `json:"target"`
	Entries         int    `json:"entries"`
	Bytes           int64  `json:"bytes"`
	OldestExpiresMs int64  `json:"oldest_expires_ms"`
	TTLSeconds      int64  `json:"ttl_seconds"`
}

func fetchMailboxStatus(cfg Config, target string) (mailboxStatus, error) {
	var status mailboxStatus
	token, err := loadToken(cfg.TokenFile)
	if err != nil {
		return status, err
	}
	relayToken, _ := DeriveSubKeys(token)

	endpoint := fmt.Sprintf("http://%s/mailbox?target=%s",
		chunkBaseAddr(cfg), url.QueryEscape(target))
	request, err := http.NewRequest(http.MethodGet, endpoint, nil)
	if err != nil {
		return status, err
	}
	request.Header.Set("X-Gaur-Token", relayToken)

	response, err := chunkHTTPClient.Do(request)
	if err != nil {
		return status, fmt.Errorf("cannot reach the relay: %w", err)
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		return status, fmt.Errorf("the relay refused the query (%s)", response.Status)
	}
	if err := json.NewDecoder(response.Body).Decode(&status); err != nil {
		return status, fmt.Errorf("could not read the relay's answer: %w", err)
	}
	return status, nil
}

func runPending(cfg Config, target string) error {
	if !isValidDeviceID(target) {
		return usageControlError("pending needs a device id, not a name; `gaur-share trusted` lists the ids")
	}
	status, err := fetchMailboxStatus(cfg, target)
	if err != nil {
		return err
	}
	if status.Entries == 0 {
		fmt.Printf("Nothing queued for %s.\n", singleLineDisplayName(target))
		return nil
	}
	remaining := time.Until(time.UnixMilli(status.OldestExpiresMs)).Round(time.Minute)
	fmt.Printf("Queued for %s: %d item(s), %s\n",
		singleLineDisplayName(target), status.Entries, humanBytes(status.Bytes))
	if remaining > 0 {
		fmt.Printf("Oldest entry expires in about %s; the rest follow within the same window.\n",
			remaining)
	} else {
		fmt.Println("The oldest entry is about to expire.")
	}
	fmt.Println("It is delivered when the device next connects.")
	return nil
}

// humanBytes keeps the sizes in this output readable without a dependency.
func humanBytes(n int64) string {
	const unit = 1024
	if n < unit {
		return fmt.Sprintf("%d B", n)
	}
	value := float64(n)
	for _, suffix := range []string{"KiB", "MiB", "GiB"} {
		value /= unit
		if value < unit {
			return fmt.Sprintf("%.1f %s", value, suffix)
		}
	}
	return fmt.Sprintf("%.1f TiB", value/unit)
}
