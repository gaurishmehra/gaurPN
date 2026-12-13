package main

// The /mailbox endpoint answers "what is the relay holding for this device".
// It is the only route that reports queue state for an arbitrary target id, so
// it must never answer without the cluster token and never accept a target
// that is not a device id. These tests pin the routing table as much as the
// handler: newRelayMux is what main() serves, so a handler that stopped being
// registered, or one registered without its gate, fails here.

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"testing"
	"time"
)

// mailboxFixture boots the real routing table against a hub with one queued
// envelope, and returns the base URL.
func mailboxFixture(t *testing.T, token string) (string, *Mailbox) {
	t.Helper()
	mailbox := NewMailbox(time.Hour, 4<<20, 4<<20)
	t.Cleanup(mailbox.Close)
	hub := NewHub([]byte(token), mustChunkStore(t, "", 0, 0), mailbox)
	t.Cleanup(hub.Close)
	mailbox.Put("device-target", []byte("sealed"))

	server := httptest.NewServer(newRelayMux(hub))
	t.Cleanup(server.Close)
	return server.URL, mailbox
}

func getMailbox(t *testing.T, base, target, token string) *http.Response {
	t.Helper()
	request, err := http.NewRequest(http.MethodGet, base+"/mailbox?target="+url.QueryEscape(target), nil)
	if err != nil {
		t.Fatalf("request: %v", err)
	}
	if token != "" {
		request.Header.Set("X-Gaur-Token", token)
	}
	response, err := http.DefaultClient.Do(request)
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	t.Cleanup(func() { _ = response.Body.Close() })
	_, _ = io.Copy(io.Discard, response.Body)
	return response
}

func TestMailboxEndpointRequiresTheToken(t *testing.T) {
	base, _ := mailboxFixture(t, "endpoint-token")

	if got := getMailbox(t, base, "device-target", "").StatusCode; got != http.StatusUnauthorized {
		t.Fatalf("no token: status = %d, want 401", got)
	}
	// The handler is reached, so this is the token check and not a 404.
	if got := getMailbox(t, base, "device-target", "wrong-token").StatusCode; got != http.StatusUnauthorized {
		t.Fatalf("wrong token: status = %d, want 401", got)
	}
}

func TestMailboxEndpointAcceptsTheToken(t *testing.T) {
	base, _ := mailboxFixture(t, "endpoint-token")

	request, err := http.NewRequest(http.MethodGet, base+"/mailbox?target=device-target", nil)
	if err != nil {
		t.Fatalf("request: %v", err)
	}
	request.Header.Set("X-Gaur-Token", "endpoint-token")
	response, err := http.DefaultClient.Do(request)
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want 200", response.StatusCode)
	}
	var status MailboxStatus
	if err := json.NewDecoder(response.Body).Decode(&status); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if status.Target != "device-target" || status.Entries != 1 {
		t.Fatalf("status = %+v, want one entry for device-target", status)
	}
	if status.Bytes == 0 {
		t.Fatal("bytes should report the queued size")
	}
}

// A target is a device id, and nothing else. Without this the endpoint would
// accept arbitrary strings and could be used to probe map keys.
func TestMailboxEndpointRejectsANonDeviceTarget(t *testing.T) {
	base, _ := mailboxFixture(t, "endpoint-token")

	for _, target := range []string{"", "has spaces", "../escape", "semi;colon", string(make([]byte, 80))} {
		status := getMailbox(t, base, target, "endpoint-token").StatusCode
		if status != http.StatusUnauthorized {
			t.Fatalf("target %q: status = %d, want 401 (rejected before any lookup)", target, status)
		}
	}
}

// The endpoint reports metadata only. A queue entry must never leak its bytes.
func TestMailboxEndpointReportIsMetadataOnly(t *testing.T) {
	base, _ := mailboxFixture(t, "endpoint-token")
	request, err := http.NewRequest(http.MethodGet, base+"/mailbox?target=device-target", nil)
	if err != nil {
		t.Fatalf("request: %v", err)
	}
	request.Header.Set("X-Gaur-Token", "endpoint-token")
	response, err := http.DefaultClient.Do(request)
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	defer response.Body.Close()
	body, err := io.ReadAll(response.Body)
	if err != nil {
		t.Fatalf("read: %v", err)
	}
	if bytesContains(body, []byte("sealed")) {
		t.Fatalf("the reply carried queue contents: %s", body)
	}
}

func bytesContains(haystack, needle []byte) bool {
	if len(needle) == 0 || len(needle) > len(haystack) {
		return false
	}
	for i := 0; i+len(needle) <= len(haystack); i++ {
		match := true
		for j := range needle {
			if haystack[i+j] != needle[j] {
				match = false
				break
			}
		}
		if match {
			return true
		}
	}
	return false
}
