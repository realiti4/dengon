package codex

import (
	"context"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

// fakeCodex writes a stand-in for the codex command that records how it was
// called and then behaves as the script says.
func fakeCodex(t *testing.T, script string) (binary, callLog string) {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("the stand-in is a shell script")
	}
	dir := t.TempDir()
	callLog = filepath.Join(dir, "calls")
	binary = filepath.Join(dir, "codex")
	body := "#!/bin/sh\nprintf '%s\\n' \"$@\" > " + callLog + "\n" + script + "\n"
	if err := os.WriteFile(binary, []byte(body), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("DENGON_CODEX", binary)
	return binary, callLog
}

func TestQueuePassesTheThreadAndMessageAndReturnsTheReceipt(t *testing.T) {
	_, callLog := fakeCodex(t, `echo "some notice"; echo "Queued message q-7 for thread t-1."`)
	const message = "[dengon request 0123456789abcdef] a question\n\nwith two paragraphs and \"quotes\""

	receipt, err := Queue(context.Background(), "t-1", message)
	if err != nil {
		t.Fatal(err)
	}
	if receipt != "Queued message q-7 for thread t-1." {
		t.Fatalf("want Codex's own receipt line, got %q", receipt)
	}
	calls, _ := os.ReadFile(callLog)
	want := "queue\n--thread\nt-1\n--message\n" + message + "\n"
	if string(calls) != want {
		t.Fatalf("codex was called with:\n%q\nwant:\n%q", calls, want)
	}
}

func TestQueueReportsARefusalFromCodex(t *testing.T) {
	fakeCodex(t, `echo "error: no session named t-missing" >&2; exit 3`)
	_, err := Queue(context.Background(), "t-missing", "message")
	if err == nil || !strings.Contains(err.Error(), "no session named t-missing") {
		t.Fatalf("want Codex's own error passed on, got %v", err)
	}
}

// A stand-in for `codex app-server`: it answers the opening request and then
// one request per chat, the way Codex does, one JSON object per line.
const fakeAppServer = `while IFS= read -r line; do
  case "$line" in
    *'"method":"initialize"'*) echo '{"id":0,"result":{"userAgent":"stand-in"}}' ;;
    *'"threadId":"t-named"'*) echo '{"method":"some/notification","params":{}}'; echo '{"id":1,"result":{"thread":{"id":"t-named","name":"Roadmap review","cwd":"/p"}}}' ;;
    *'"threadId":"t-untitled"'*) echo '{"id":2,"result":{"thread":{"id":"t-untitled","name":null}}}' ;;
    *'"threadId":"t-unknown"'*) echo '{"id":3,"error":{"code":-32600,"message":"thread not loaded: t-unknown"}}' ;;
  esac
done`

func TestTitlesReturnsTheTitlesCodexKnows(t *testing.T) {
	_, callLog := fakeCodex(t, fakeAppServer)
	titles := Titles(context.Background(), []string{"t-named", "t-untitled", "t-unknown"})
	if len(titles) != 1 || titles["t-named"] != "Roadmap review" {
		t.Fatalf("want the one title Codex has, got %v", titles)
	}
	if calls, _ := os.ReadFile(callLog); strings.TrimSpace(string(calls)) != "app-server" {
		t.Fatalf("titles must come from Codex's app server, called with %q", calls)
	}
}

func TestTitlesGivesUpQuietly(t *testing.T) {
	TitleTimeout = 300 * time.Millisecond
	defer func() { TitleTimeout = 3 * time.Second }()

	// Codex never answers.
	fakeCodex(t, `sleep 30`)
	start := time.Now()
	if titles := Titles(context.Background(), []string{"t-named"}); len(titles) != 0 {
		t.Fatalf("a silent Codex gives no titles, got %v", titles)
	}
	if waited := time.Since(start); waited > 3*time.Second {
		t.Fatalf("a title lookup must not hold a review up, waited %v", waited)
	}
	// Codex fails outright, or there is nothing to ask.
	fakeCodex(t, `echo "error: unknown command" >&2; exit 2`)
	if titles := Titles(context.Background(), []string{"t-named"}); len(titles) != 0 {
		t.Fatalf("a failing Codex gives no titles, got %v", titles)
	}
	if titles := Titles(context.Background(), nil); len(titles) != 0 {
		t.Fatalf("no chats, no titles, got %v", titles)
	}
}
