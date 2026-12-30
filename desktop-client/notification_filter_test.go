package main

import (
	"os"
	"slices"
	"testing"
)

func withLocalProcesses(t *testing.T, names []string) {
	t.Helper()
	old := localProcessNames
	localProcessNames = func() []string { return names }
	t.Cleanup(func() { localProcessNames = old })
}

// normalizedMailClients is the alias list as notificationSourceKeys emits it,
// so the expectations follow the table instead of restating it.
func normalizedMailClients() []string {
	out := make([]string, 0, len(desktopMailClients))
	for _, name := range desktopMailClients {
		out = append(out, normalizedProcessName(name))
	}
	return out
}

func joinKeys(prefix []string, rest []string) []string {
	out := make([]string, 0, len(prefix)+len(rest))
	out = append(out, prefix...)
	return append(out, rest...)
}

func TestNotificationSourceKeys(t *testing.T) {
	cases := []struct {
		name string
		app  string
		pkg  string
		want []string
	}{
		{
			name: "telegram uses all meaningful package segments",
			app:  "Telegram",
			pkg:  "org.telegram.messenger",
			want: []string{"telegram"},
		},
		{
			name: "generic package segments are dropped",
			app:  "",
			pkg:  "com.android.apps",
			want: nil,
		},
		{
			name: "gmail gains the desktop mail clients",
			app:  "Gmail",
			pkg:  "com.google.android.gm",
			want: joinKeys([]string{"gmail"}, normalizedMailClients()),
		},
		{
			name: "outlook keeps its label words and gains the mail clients",
			app:  "Outlook",
			pkg:  "com.microsoft.office.outlook",
			want: joinKeys([]string{"outlook", "microsoft", "office"}, normalizedMailClients()),
		},
		{
			name: "k-9 mail maps through its package alone",
			app:  "",
			pkg:  "com.fsck.k9",
			want: joinKeys([]string{"fsck"}, normalizedMailClients()),
		},
		{
			name: "thunderbird for android collapses onto one key",
			app:  "Thunderbird",
			pkg:  "net.thunderbird.android",
			want: []string{
				"thunderbird", "geary", "betterbird", "evolution",
				"kmail", "kontact", "clawsmail", "mailspring",
			},
		},
		{
			name: "display name words are separate keys",
			app:  "Google Messages",
			pkg:  "com.google.android.apps.messaging",
			want: []string{"googlemessages", "messages", "messaging"},
		},
		{
			name: "short segments never match",
			app:  "X",
			pkg:  "com.x.y",
			want: nil,
		},
		{
			name: "duplicates collapse",
			app:  "Slack",
			pkg:  "com.Slack",
			want: []string{"slack"},
		},
		{
			name: "whatsapp gains its rebranded desktop clients",
			app:  "WhatsApp",
			pkg:  "com.whatsapp",
			want: []string{"whatsapp", "zapfast", "karere"},
		},
		{
			name: "whatsapp business inherits the aliases",
			app:  "",
			pkg:  "com.whatsapp.w4b",
			want: []string{"whatsapp", "zapfast", "karere"},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := notificationSourceKeys(tc.app, tc.pkg)
			if !slices.Equal(got, tc.want) {
				t.Fatalf("notificationSourceKeys(%q, %q) = %q, want %q", tc.app, tc.pkg, got, tc.want)
			}
		})
	}
}

func TestNotificationAppRunning(t *testing.T) {
	cases := []struct {
		name  string
		procs []string
		app   string
		pkg   string
		want  bool
	}{
		{
			name:  "telegram desktop is running",
			procs: []string{"bash", "telegram-desktop", "firefox"},
			app:   "Telegram",
			pkg:   "org.telegram.messenger",
			want:  true,
		},
		{
			name:  "matching full path on macOS",
			procs: []string{"/Applications/Telegram.app/Contents/MacOS/Telegram"},
			app:   "Telegram",
			pkg:   "org.telegram.messenger",
			want:  true,
		},
		{
			name:  "windows executable suffix",
			procs: []string{"Telegram.exe", "explorer.exe"},
			app:   "Telegram",
			pkg:   "org.telegram.messenger",
			want:  true,
		},
		{
			name:  "telegram is not running",
			procs: []string{"bash", "firefox", "code"},
			app:   "Telegram",
			pkg:   "org.telegram.messenger",
			want:  false,
		},
		{
			name:  "desktop payload has no package and is never suppressed",
			procs: []string{"desktop", "gaur-share"},
			app:   "Desktop",
			pkg:   "",
			want:  false,
		},
		{
			name:  "app installed but only in a browser is not a process match",
			procs: []string{"chrome", "firefox"},
			app:   "Gmail",
			pkg:   "com.google.android.gm",
			want:  false,
		},
		{
			name:  "spotify process matches package token",
			procs: []string{"spotify"},
			app:   "Spotify",
			pkg:   "com.spotify.music",
			want:  true,
		},
		{
			name:  "whatsapp matches the zapfast desktop client",
			procs: []string{"zapfast", "bash"},
			app:   "WhatsApp",
			pkg:   "com.whatsapp",
			want:  true,
		},
		{
			name:  "whatsapp business matches the karere desktop client",
			procs: []string{"karere"},
			app:   "",
			pkg:   "com.whatsapp.w4b",
			want:  true,
		},
		{
			name:  "geary running suppresses a gmail mirror",
			procs: []string{"bash", "geary"},
			app:   "Gmail",
			pkg:   "com.google.android.gm",
			want:  true,
		},
		{
			name:  "thunderbird running suppresses an outlook mirror",
			procs: []string{"thunderbird"},
			app:   "Outlook",
			pkg:   "com.microsoft.office.outlook",
			want:  true,
		},
		{
			name:  "evolution mail window suppresses a gmail mirror",
			procs: []string{"evolution"},
			app:   "Gmail",
			pkg:   "com.google.android.gm",
			want:  true,
		},
		{
			name: "evolution background helpers are not an open mail window",
			// These are the names ps really prints: the kernel truncates
			// comm to 15 characters and the GNOME calendar autostarts them.
			procs: []string{"evolution-sourc", "evolution-addre", "evolution-alarm"},
			app:   "Gmail",
			pkg:   "com.google.android.gm",
			want:  false,
		},
		{
			name:  "k-9 mail is suppressed by a desktop mail client",
			procs: []string{"kmail"},
			app:   "",
			pkg:   "com.fsck.k9",
			want:  true,
		},
		{
			name:  "mail mirror survives with no mail client open",
			procs: []string{"bash", "firefox", "code"},
			app:   "Outlook",
			pkg:   "com.microsoft.office.outlook",
			want:  false,
		},
		{
			name:  "windows outlook matches its own label without the alias",
			procs: []string{"OUTLOOK.EXE", "explorer.exe"},
			app:   "Outlook",
			pkg:   "com.microsoft.office.outlook",
			want:  true,
		},
		{
			name:  "short label does not match an unrelated long process",
			procs: []string{"kworker/u16:0"},
			app:   "Work",
			pkg:   "com.example.work",
			want:  false,
		},
		{
			name:  "short label still matches an exact process name",
			procs: []string{"work"},
			app:   "Work",
			pkg:   "com.example.work",
			want:  true,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			withLocalProcesses(t, tc.procs)
			payload := mirroredNotification{App: tc.app, Package: tc.pkg}
			if got := notificationAppRunning(payload); got != tc.want {
				t.Fatalf("notificationAppRunning(%q, %q) = %v, want %v", tc.app, tc.pkg, got, tc.want)
			}
		})
	}
}

func TestNotificationAppRunningIgnoresOwnProcess(t *testing.T) {
	oldArgs := os.Args
	os.Args = []string{"gaur-share"}
	t.Cleanup(func() { os.Args = oldArgs })
	withLocalProcesses(t, []string{"gaur-share"})

	// "share" is a substring of the client's own name; it must not count as
	// the source app running.
	payload := mirroredNotification{App: "Share", Package: "com.example.share"}
	if notificationAppRunning(payload) {
		t.Fatal("the client's own process must never suppress a notification")
	}
}

func TestNotificationAppRunningSkipsLookupWithoutPackage(t *testing.T) {
	old := localProcessNames
	localProcessNames = func() []string {
		t.Fatal("process lookup must not run for a payload without a package")
		return nil
	}
	t.Cleanup(func() { localProcessNames = old })

	if notificationAppRunning(mirroredNotification{App: "Telegram"}) {
		t.Fatal("packageless payloads are always shown")
	}
}

func TestListLocalProcessNamesReturnsSomething(t *testing.T) {
	if testing.Short() {
		t.Skip("spawns the platform process lister")
	}
	if names := listLocalProcessNames(); len(names) == 0 {
		t.Fatal("expected at least one running process")
	}
}
