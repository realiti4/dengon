package claude

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

// fakeClaude writes a stand-in for the claude command that records how it
// was called and where, and then behaves as the script says.
func fakeClaude(t *testing.T, script string) (callLog string) {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("the stand-in is a shell script")
	}
	dir := t.TempDir()
	callLog = filepath.Join(dir, "calls")
	binary := filepath.Join(dir, "claude")
	body := "#!/bin/sh\n{ pwd; printf '%s\\n' \"$@\"; } > " + callLog + "\n" + script + "\n"
	if err := os.WriteFile(binary, []byte(body), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("DENGON_CLAUDE", binary)
	return callLog
}

func TestStartRunsInTheFolderAndReturnsTheIdClaudeCodePrinted(t *testing.T) {
	callLog := fakeClaude(t, `echo "Starting background service…"; echo "backgrounded · 0a1b2c3d · handoff"; echo "  claude attach 0a1b2c3d    open in this terminal"`)
	folder, _ := filepath.EvalSymlinks(t.TempDir())
	const prompt = "--not-an-option \"quoted\"\nsecond line"

	id, err := Start(context.Background(), StartOptions{
		Folder: folder, Name: "handoff from shop (0123456789abcdef)", Model: "opus", Effort: "high", Mode: "auto",
		AllowedTools: []string{"mcp__dengon__read", "mcp__dengon__reply"}, Prompt: prompt,
	})
	if err != nil || id != "0a1b2c3d" {
		t.Fatalf("want the printed id, got %q, %v", id, err)
	}
	calls, _ := os.ReadFile(callLog)
	want := folder + "\n--bg\n--name\nhandoff from shop (0123456789abcdef)\n--model\nopus\n--effort\nhigh\n--permission-mode\nauto\n" +
		"--allowedTools\nmcp__dengon__read,mcp__dengon__reply\n--settings\n{\"worktree\":{\"bgIsolation\":\"none\"}}\n--\n" + prompt + "\n"
	if string(calls) != want {
		t.Fatalf("claude was called with:\n%q\nwant:\n%q", calls, want)
	}

	// What the user did not set is not passed, so the project's own
	// settings decide. Where the session edits is always said: here, in a
	// worktree of its own.
	if _, err := Start(context.Background(), StartOptions{Folder: folder, Name: "n", Prompt: "p", Worktree: true}); err != nil {
		t.Fatal(err)
	}
	calls, _ = os.ReadFile(callLog)
	if want := folder + "\n--bg\n--name\nn\n--settings\n{\"worktree\":{\"bgIsolation\":\"worktree\"}}\n--\np\n"; string(calls) != want {
		t.Fatalf("with nothing set, claude was called with:\n%q\nwant:\n%q", calls, want)
	}
}

func TestStartPassesOnARefusalAndTellsAnUnnamedSuccessApart(t *testing.T) {
	fakeClaude(t, `echo "Workspace not trusted. Run claude in /work/new once and accept the trust prompt, then retry." >&2; exit 1`)
	folder := t.TempDir()
	if id, err := Start(context.Background(), StartOptions{Folder: folder, Name: "n", Prompt: "p"}); err == nil || id != "" ||
		!strings.Contains(err.Error(), "Workspace not trusted") || errors.Is(err, ErrOutcomeUnknown) {
		t.Fatalf("a refusal is passed on in Claude Code's words, got %q, %v", id, err)
	}

	// Success whose output names no session: no id, and no error either.
	fakeClaude(t, `echo "started"`)
	if id, err := Start(context.Background(), StartOptions{Folder: folder, Name: "n", Prompt: "p"}); err != nil || id != "" {
		t.Fatalf("want no id and no error, got %q, %v", id, err)
	}
}

func TestSessionsReadsClaudeCodesList(t *testing.T) {
	callLog := fakeClaude(t, `cat <<'EOF'
[
 {"pid": 1, "cwd": "/work/shop", "kind": "interactive", "startedAt": 1, "sessionId": "aaaaaaaa-1111", "name": "shop", "status": "busy"},
 {"pid": 2, "id": "0a1b2c3d", "cwd": "/work/forecast", "kind": "background", "startedAt": 2, "sessionId": "0a1b2c3d-1111", "name": "handoff", "status": "waiting", "state": "blocked", "waitingFor": "permission prompt"},
 {"pid": 3, "id": "4e5f6a7b", "cwd": "/work/forecast", "kind": "background", "startedAt": 3, "sessionId": "4e5f6a7b-2222", "name": "other", "status": "idle", "state": "done", "waitingFor": null},
 {"id": "8c9d0e1f", "cwd": "/work/forecast", "kind": "background", "startedAt": 4, "sessionId": "8c9d0e1f-3333", "name": "ended", "status": null, "state": "stopped", "waitingFor": null}
]
EOF`)
	sessions, err := Sessions(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(sessions) != 4 {
		t.Fatalf("want four sessions, got %+v", sessions)
	}
	// How a session stands is its state. A stopped one has no status at all.
	var standing []string
	for _, session := range sessions {
		standing = append(standing, session.Standing())
	}
	if got := strings.Join(standing, ","); got != "working,blocked,done,stopped" {
		t.Fatalf("how the sessions stand: %s", got)
	}
	// Listed without a state, a session is placed by what its process does.
	for status, want := range map[string]string{"busy": "working", "waiting": "blocked", "idle": "done", "": "unknown"} {
		if got := (Session{Status: status}).Standing(); got != want {
			t.Fatalf("with the status %q and no state want %s, got %s", status, want, got)
		}
	}
	if got := sessions[0]; got.Kind != Interactive || got.ID != "" || got.SessionID != "aaaaaaaa-1111" || got.Folder != "/work/shop" {
		t.Fatalf("the open chat was read as %+v", got)
	}
	if got := sessions[1]; got.Kind != Background || got.ID != "0a1b2c3d" || got.Status != "waiting" || got.WaitingFor != "permission prompt" || got.Name != "handoff" {
		t.Fatalf("the waiting session was read as %+v", got)
	}
	if got := sessions[2]; got.Status != "idle" || got.WaitingFor != "" {
		t.Fatalf("the finished session was read as %+v", got)
	}
	if calls, _ := os.ReadFile(callLog); !strings.HasSuffix(string(calls), "\nagents\n--json\n--all\n") {
		t.Fatalf("claude was called with %q", calls)
	}

	fakeClaude(t, `echo "unknown command" >&2; exit 2`)
	if _, err := Sessions(context.Background()); err == nil || !strings.Contains(err.Error(), "unknown command") {
		t.Fatalf("a failure is passed on, got %v", err)
	}
	fakeClaude(t, `echo "no sessions"`)
	if _, err := Sessions(context.Background()); err == nil {
		t.Fatal("output without a list is an error")
	}
}
