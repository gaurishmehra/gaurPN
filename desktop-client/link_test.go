package main

import "testing"

func TestChooseRoute(t *testing.T) {
	tests := []struct {
		name      string
		mode      string
		reachable bool
		hasKey    bool
		want      relayRoute
		wantErr   bool
	}{
		{name: "auto prefers the tunnel", mode: "auto", reachable: true, hasKey: true, want: routeTunnel},
		{name: "auto falls back to the key", mode: "auto", reachable: false, hasKey: true, want: routeDirect},
		{name: "auto without a key keeps the tunnel", mode: "auto", reachable: false, hasKey: false, want: routeTunnel},
		{name: "empty mode behaves like auto", mode: "", reachable: false, hasKey: true, want: routeDirect},
		{name: "tunnel is forced", mode: "tunnel", reachable: false, hasKey: true, want: routeTunnel},
		{name: "direct is forced", mode: "direct", reachable: true, hasKey: true, want: routeDirect},
		{name: "direct needs a key", mode: "direct", reachable: true, hasKey: false, wantErr: true},
		{name: "unknown mode is refused", mode: "sideways", reachable: true, hasKey: true, wantErr: true},
		{name: "mode is case and space insensitive", mode: "  Direct ", reachable: true, hasKey: true, want: routeDirect},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got, err := chooseRoute(tc.mode, tc.reachable, tc.hasKey)
			if tc.wantErr {
				if err == nil {
					t.Fatalf("expected an error, got route %v", got)
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if got != tc.want {
				t.Fatalf("got %v, want %v", got, tc.want)
			}
		})
	}
}
