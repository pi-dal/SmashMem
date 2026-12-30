package main

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/pi-dal/smashmem/internal/store"
)

type processInfo struct {
	comm string
	args string
}

var uuidSuffixRE = regexp.MustCompile(`([0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12})`)

var (
	callerOnce    sync.Once
	cachedAgent   string
	cachedSession string
)

func currentCallerIdentity() (agent, session string) {
	callerOnce.Do(func() {
		cachedAgent, cachedSession = detectCallerIdentity(os.Getenv, nil)
		if cachedAgent == "cli" {
			// Only inspect ancestor process tree when env vars didn't already identify the harness.
			cachedAgent, cachedSession = detectCallerIdentity(os.Getenv, inspectAncestorProcesses(8))
		}
	})
	return cachedAgent, cachedSession
}

func detectCallerIdentity(getenv func(string) string, ancestors []processInfo) (agent, session string) {
	if explicit := strings.TrimSpace(getenv("SMASHMEM_AGENT")); explicit != "" {
		return store.NormalizeAgentID(explicit), strings.TrimSpace(getenv("SMASHMEM_SESSION"))
	}

	// 1. Pi coding agent env vars
	if sid := strings.TrimSpace(getenv("PI_SESSION_ID")); sid != "" {
		return "pi", sid
	}
	if sf := strings.TrimSpace(getenv("PI_SESSION_FILE")); sf != "" {
		if m := uuidSuffixRE.FindStringSubmatch(filepath.Base(sf)); len(m) > 1 {
			return "pi", m[1]
		}
		return "pi", ""
	}
	for _, k := range []string{"PI_CODING_AGENT", "PI_CODING_AGENT_DIR", "PI_CODING_AGENT_SESSION_DIR"} {
		if strings.TrimSpace(getenv(k)) != "" {
			return "pi", ""
		}
	}

	// 2. Claude Code env vars
	for _, k := range []string{"CLAUDECODE", "CLAUDE_CODE_ENTRYPOINT", "CLAUDE_PROJECT_DIR"} {
		if strings.TrimSpace(getenv(k)) != "" {
			return "claude", strings.TrimSpace(getenv("CLAUDE_SESSION_ID"))
		}
	}

	// 3. Codex CLI env vars
	if tid := strings.TrimSpace(getenv("CODEX_THREAD_ID")); tid != "" {
		return "codex", tid
	}
	for _, k := range []string{"CODEX_SANDBOX", "CODEX_SANDBOX_NETWORK_DISABLED", "CODEX_CI"} {
		if strings.TrimSpace(getenv(k)) != "" {
			return "codex", ""
		}
	}

	// 4. Google Antigravity / OpenCode / Cursor env vars
	for _, k := range []string{"ANTIGRAVITY_AGENT", "ANTIGRAVITY_CLI_ALIAS", "AGY_SESSION_ID"} {
		if strings.TrimSpace(getenv(k)) != "" {
			return "agy", strings.TrimSpace(getenv("AGY_SESSION_ID"))
		}
	}
	for _, k := range []string{"OPENCODE", "OPENCODE_CLIENT"} {
		if strings.TrimSpace(getenv(k)) != "" {
			return "opencode", ""
		}
	}
	for _, k := range []string{"CURSOR_TRACE_ID", "CURSOR_AGENT"} {
		if strings.TrimSpace(getenv(k)) != "" {
			return "cursor", ""
		}
	}

	// 5. Ancestor process tree inspection (careful never to match /Users/pi-dal username substrings!).
	for _, p := range ancestors {
		if ag := classifyProcessAgent(p); ag != "" {
			return ag, ""
		}
	}
	return "cli", ""
}

func classifyProcessAgent(p processInfo) string {
	commBase := strings.ToLower(filepath.Base(strings.TrimSpace(p.comm)))
	switch commBase {
	case "pi":
		return "pi"
	case "claude":
		return "claude"
	case "codex":
		return "codex"
	case "agy", "antigravity":
		return "agy"
	case "opencode":
		return "opencode"
	}

	lowArgs := strings.ToLower(p.args)
	switch {
	case strings.Contains(lowArgs, "pi-coding-agent"):
		return "pi"
	case strings.Contains(lowArgs, "@anthropic-ai/claude-code") || strings.Contains(lowArgs, "/claude-code/"):
		return "claude"
	case strings.Contains(lowArgs, "@openai/codex"):
		return "codex"
	case strings.Contains(lowArgs, "antigravity-cli"):
		return "agy"
	}

	// Check argv token basenames (e.g. "node /path/to/bin/pi") while ignoring flags and non-executable working dir args.
	for _, tok := range strings.Fields(p.args) {
		if strings.HasPrefix(tok, "-") || strings.Contains(tok, "=") {
			continue
		}
		switch strings.ToLower(filepath.Base(tok)) {
		case "pi":
			return "pi"
		case "claude":
			return "claude"
		case "codex":
			return "codex"
		case "agy", "antigravity":
			return "agy"
		case "opencode":
			return "opencode"
		}
	}
	return ""
}

func inspectAncestorProcesses(maxDepth int) []processInfo {
	var out []processInfo
	pid := os.Getppid()
	for i := 0; i < maxDepth && pid > 1; i++ {
		ctx, cancel := context.WithTimeout(context.Background(), 80*time.Millisecond)
		cmd := exec.CommandContext(ctx, "ps", "-o", "ppid=,comm=", "-p", strconv.Itoa(pid))
		raw1, err1 := cmd.Output()
		cancel()
		if err1 != nil {
			break
		}
		line1 := strings.TrimSpace(string(raw1))
		fields := strings.Fields(line1)
		if len(fields) < 2 {
			break
		}
		nextPID, err := strconv.Atoi(fields[0])
		if err != nil {
			break
		}
		comm := strings.Join(fields[1:], " ")

		ctx2, cancel2 := context.WithTimeout(context.Background(), 80*time.Millisecond)
		raw2, _ := exec.CommandContext(ctx2, "ps", "-o", "args=", "-p", strconv.Itoa(pid)).Output()
		cancel2()

		out = append(out, processInfo{
			comm: comm,
			args: strings.TrimSpace(string(raw2)),
		})
		if nextPID == pid {
			break
		}
		pid = nextPID
	}
	return out
}
