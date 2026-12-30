package main

import "testing"

func TestDetectCallerIdentityFromEnvAndAncestors(t *testing.T) {
	cases := []struct {
		name      string
		env       map[string]string
		ancestors []processInfo
		wantAgent string
		wantSess  string
	}{
		{
			name:      "Pi session ID env",
			env:       map[string]string{"PI_SESSION_ID": "01a2c770-88c3-7560-ba7d-8f3b839c1129"},
			wantAgent: "pi",
			wantSess:  "01a2c770-88c3-7560-ba7d-8f3b839c1129",
		},
		{
			name: "Pi session file env extracts UUID",
			env: map[string]string{
				"PI_SESSION_FILE": "/Users/pi-dal/.pi/agent/sessions/--Users-pi-dal--/2026-12-30T14-52-50-755Z_01a2c770-88c3-7560-ba7d-8f3b839c1129.jsonl",
			},
			wantAgent: "pi",
			wantSess:  "01a2c770-88c3-7560-ba7d-8f3b839c1129",
		},
		{
			name: "Pi ancestor process via mise node shim",
			ancestors: []processInfo{
				{comm: "/bin/zsh", args: "/bin/zsh -c smashmem memories list"},
				{
					comm: "/Users/pi-dal/.local/share/mise/installs/node/26.15.1/bin/node",
					args: "/Users/pi-dal/.local/share/mise/installs/node/26.15.1/bin/node /Users/pi-dal/.local/share/mise/installs/npm-earendil-works-pi-coding-agent/1.0.0/bin/pi",
				},
			},
			wantAgent: "pi",
		},
		{
			name: "User home dir /Users/pi-dal in plain terminal must NOT false-positive as pi",
			ancestors: []processInfo{
				{comm: "/bin/zsh", args: "-zsh"},
				{comm: "/Applications/Ghostty.app/Contents/MacOS/ghostty", args: "/Applications/Ghostty.app/Contents/MacOS/ghostty --working-directory=/Users/pi-dal/Developer/SmashMem"},
			},
			wantAgent: "cli",
		},
		{
			name:      "Claude Code env",
			env:       map[string]string{"CLAUDECODE": "1"},
			wantAgent: "claude",
		},
		{
			name:      "Codex thread env",
			env:       map[string]string{"CODEX_THREAD_ID": "cx-thread-42"},
			wantAgent: "codex",
			wantSess:  "cx-thread-42",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			gotAgent, gotSess := detectCallerIdentity(func(k string) string {
				return tc.env[k]
			}, tc.ancestors)
			if gotAgent != tc.wantAgent || gotSess != tc.wantSess {
				t.Fatalf("detectCallerIdentity() = (%q, %q), want (%q, %q)", gotAgent, gotSess, tc.wantAgent, tc.wantSess)
			}
		})
	}
}
