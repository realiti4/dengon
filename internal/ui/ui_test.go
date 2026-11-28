package ui

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/realiti4/dengon/internal/store"
)

var (
	backend  = store.Party{Host: "claude", Session: "aaaaaaaa-chat-backend"}
	frontend = store.Party{Host: "claude", Session: "bbbbbbbb-chat-frontend"}
	reviewer = store.Party{Host: "codex", Session: "thread-reviewer"}
)

// window sets up a store with two Claude chats and a Codex reviewer, and the
// page that shows it.
func newWindow(t *testing.T) (http.Handler, *store.Store, string) {
	t.Helper()
	dir := t.TempDir()
	st, err := store.Open(filepath.Join(dir, "dengon.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	ctx := context.Background()
	st.Touch(ctx, backend, "/work/backend", "desk-1", "running")
	st.Touch(ctx, frontend, "/work/frontend", "desk-1", "running")
	st.Touch(ctx, reviewer, "/work/backend", "desk-1", "Stop")
	st.SetName(ctx, "Frontend", frontend)
	handler := Handler(Config{
		Store: st, Machine: "desk-1", DataDir: dir, Token: "secret-part",
		Titles: func(ctx context.Context, threads []string) map[string]string {
			return map[string]string{"thread-reviewer": "Plan review"}
		},
		ClaudeTitle: func(project, session string) string {
			return map[string]string{backend.Session: "Contract work", frontend.Session: "Checkout redesign"}[session]
		},
	})
	return handler, st, dir
}

func get(t *testing.T, handler http.Handler, method, host, path string) (int, string) {
	t.Helper()
	request := httptest.NewRequest(method, "http://"+host+path, nil)
	request.Host = host
	recorder := httptest.NewRecorder()
	handler.ServeHTTP(recorder, request)
	body, _ := io.ReadAll(recorder.Result().Body)
	return recorder.Code, string(body)
}

func TestTheWindowShowsChatsMessagesAndHowFarEachGot(t *testing.T) {
	handler, st, _ := newWindow(t)
	ctx := context.Background()

	// A held question that was answered and opened, with a file.
	done, _, _ := st.CreatePlainRequest(ctx, backend, frontend, "/work/backend", "Check stage 4.\nMore below.", []store.File{{Path: "/work/backend/contract.md", SHA256: "abcdef0123456789"}}, store.OnReplyHold)
	st.MarkQueued(ctx, done.ID, "store")
	st.AddReceipt(ctx, done.ID, "presented", "inbox")
	st.StoreAnswer(ctx, done.ID, frontend, "Stage 4 confirmed.")
	st.MarkShown(ctx, done.ID, "read")
	// A question to the reviewer that is in its chat and not answered.
	waiting, _, _ := st.CreatePlainRequest(ctx, backend, reviewer, "/work/backend", "What would you change?", nil, store.OnReplyWake)
	st.ClaimSubmission(ctx, waiting.ID)
	st.AddReceipt(ctx, waiting.ID, "submitted", "codex queue")
	st.AddReceipt(ctx, waiting.ID, "presented", "turn:t1")
	// A note whose posting was started and never finished.
	uncertain, _, _ := st.CreatePlainRequest(ctx, backend, frontend, "/work/backend", "For reference.", nil, store.OnReplyNone)
	st.MarkQueued(ctx, uncertain.ID, "store")
	st.ClaimPresenting(ctx, uncertain.ID)

	// Messages left for a folder: one that waits, one a chat took, one withdrawn.
	// They are stored directly: a chat may send only a few plain requests in a short time.
	left, _ := st.CreateRequest(ctx, backend, store.FolderParty("/work/forecast"), "/work/backend", "Run the backtest.")
	st.MarkQueued(ctx, left.ID, "store")
	picked, _ := st.CreateRequest(ctx, backend, store.FolderParty("/work/frontend"), "/work/backend", "Check the form.")
	st.MarkQueued(ctx, picked.ID, "store")
	if _, err := st.Take(ctx, picked.ID, frontend, false); err != nil {
		t.Fatal(err)
	}
	back, _ := st.CreateRequest(ctx, backend, store.FolderParty("/work/forecast"), "/work/backend", "Never mind this one.")
	st.MarkQueued(ctx, back.ID, "store")
	if err := st.Withdraw(ctx, back.ID, backend); err != nil {
		t.Fatal(err)
	}

	code, body := get(t, handler, "GET", "127.0.0.1:4000", "/secret-part/")
	if code != http.StatusOK {
		t.Fatalf("the page must be served, got %d", code)
	}
	for _, want := range []string{
		// A message for a folder: where it was sent, and whether a chat has it.
		`Contract work<span class="arrow">→</span>the folder forecast`, "waiting in the folder, taken by no chat",
		`Contract work<span class="arrow">→</span>Frontend (from the folder frontend)`, "taken by a chat, no answer yet", "taken (by claude:" + frontend.Session + ")",
		"withdrawn by its sender",
		// Chats, by what a person knows them by.
		">Frontend<", "“Checkout redesign” on its tab", "Contract work", "Plan review", "Codex · backend · desk-1", "seen running in the last three minutes",
		// Messages: who to whom, by name or title, and the first line only in the row.
		`Contract work<span class="arrow">→</span>Frontend`, `Contract work<span class="arrow">→</span>Plan review`, "Check stage 4.",
		// How far each got, and what kind it was.
		"answered, and the asking chat has it", "in the other chat, no answer yet", "delivery uncertain",
		"answer held", "tell me when answered", ">note<", "1 file",
		// Inside a message: the text, the answer, the file's revision and the steps.
		"More below.", "Stage 4 confirmed.", "revision abcdef012345", "entered the other chat", "answer handed to the asking chat (read)", "posting into the chat started",
		"it only shows, it changes nothing",
	} {
		if !strings.Contains(body, want) {
			t.Errorf("the page lacks %q", want)
		}
	}
	// The part that keeps the page current has the same content and no page around it.
	code, part := get(t, handler, "GET", "localhost:4000", "/secret-part/view")
	if code != http.StatusOK || strings.Contains(part, "<html") || !strings.Contains(part, "Stage 4 confirmed.") {
		t.Fatalf("the part for refreshing is the content without the page: %d", code)
	}
}

// What is written in a message is shown as text, whatever it contains.
func TestWhatAMessageSaysIsShownAsTextNotRun(t *testing.T) {
	handler, st, _ := newWindow(t)
	ctx := context.Background()
	request, _, _ := st.CreatePlainRequest(ctx, backend, frontend, "/work/backend", `<script>alert("x")</script> <img src=x onerror=alert(1)>`, nil, store.OnReplyHold)
	st.StoreAnswer(ctx, request.ID, frontend, `</pre><script>alert("y")</script>`)
	st.SetName(ctx, `<b>bold</b>`, backend)
	_, body := get(t, handler, "GET", "127.0.0.1:4000", "/secret-part/")
	if strings.Contains(body, `<script>alert(`) || strings.Contains(body, "<img src=x") || strings.Contains(body, "<b>bold</b>") {
		t.Fatal("text from a message or a name must never become part of the page")
	}
	if !strings.Contains(body, "&lt;script&gt;alert(") || !strings.Contains(body, "&lt;b&gt;bold&lt;/b&gt;") {
		t.Fatal("and it must still be shown, as text")
	}
}

// The page shows the text of messages, so it answers only a person's own
// browser on this computer that was given the address: a read, to a loopback
// name, with the secret part. It has nothing that changes anything.
func TestTheWindowAnswersOnlyThisComputerAndOnlyReads(t *testing.T) {
	handler, st, _ := newWindow(t)
	ctx := context.Background()
	st.CreatePlainRequest(ctx, backend, frontend, "/work/backend", "private words", nil, store.OnReplyHold)
	before, _, _ := st.Counts(ctx)

	for name, try := range map[string][3]string{
		"without the secret part":        {"GET", "127.0.0.1:4000", "/"},
		"with a wrong secret part":       {"GET", "127.0.0.1:4000", "/guess/"},
		"something beside the page":      {"GET", "127.0.0.1:4000", "/secret-part/other"},
		"under a name from the web":      {"GET", "evil.example:4000", "/secret-part/"},
		"under this computer's lan name": {"GET", "192.168.1.20:4000", "/secret-part/"},
		"a write to the page":            {"POST", "127.0.0.1:4000", "/secret-part/"},
		"a delete":                       {"DELETE", "127.0.0.1:4000", "/secret-part/view"},
	} {
		code, body := get(t, handler, try[0], try[1], try[2])
		if code == http.StatusOK || strings.Contains(body, "private words") {
			t.Errorf("%s: must be refused, got %d", name, code)
		}
	}
	for _, host := range []string{"127.0.0.1:4000", "localhost:4000", "[::1]:4000"} {
		if code, body := get(t, handler, "GET", host, "/secret-part/"); code != http.StatusOK || !strings.Contains(body, "private words") {
			t.Errorf("%s with the secret part must be served, got %d", host, code)
		}
	}
	if after, _, _ := st.Counts(ctx); after != before {
		t.Fatal("looking at the page must change nothing")
	}
}

// The refusals come from the record of calls, which holds reasons as fixed
// words. Old entries and broken lines are passed over.
func TestTheWindowCountsWhereTheToolSaidNo(t *testing.T) {
	handler, _, dir := newWindow(t)
	_, body := get(t, handler, "GET", "127.0.0.1:4000", "/secret-part/")
	if !strings.Contains(body, "Nothing is recorded yet") {
		t.Fatal("with no record of calls the page says so")
	}
	now := time.Now().Format("2006-01-02 15:04:05")
	old := time.Now().Add(-30 * 24 * time.Hour).Format("2006-01-02 15:04:05")
	lines := []string{
		`{"at":"` + now + `","tool":"ask","project":"backend","refused":true,"reason":"unknown_name"}`,
		`{"at":"` + now + `","tool":"ask","project":"backend","refused":true,"reason":"unknown_name"}`,
		`{"at":"` + now + `","tool":"ask","project":"frontend","refused":true,"reason":"limit_reached"}`,
		`{"at":"` + now + `","tool":"read","project":"backend","refused":false}`,
		`{"at":"` + old + `","tool":"ask","project":"backend","refused":true,"reason":"long_ago"}`,
		`not a line of the record`,
	}
	os.WriteFile(filepath.Join(dir, "calls.log"), []byte(strings.Join(lines, "\n")+"\n"), 0o600)
	_, body = get(t, handler, "GET", "127.0.0.1:4000", "/secret-part/")
	for _, want := range []string{"<td>unknown name</td><td>ask</td><td>backend</td><td class=\"n\">2</td>", "<td>limit reached</td>", "Out of 4 calls"} {
		if !strings.Contains(body, want) {
			t.Errorf("the page lacks %q", want)
		}
	}
	if strings.Contains(body, "long ago") {
		t.Error("a refusal older than seven days is not counted")
	}
	os.WriteFile(filepath.Join(dir, "calls.log"), []byte(`{"at":"`+now+`","tool":"read","project":"backend","refused":false}`+"\n"), 0o600)
	if _, body = get(t, handler, "GET", "127.0.0.1:4000", "/secret-part/"); !strings.Contains(body, "The tool refused nothing in 1 calls") {
		t.Error("with calls and no refusals the page says so")
	}
}

// A Claude chat that is not running and has neither a name nor a title is
// counted, not listed; it still has a label where a message mentions it.
func TestForgottenChatsAreCountedNotListed(t *testing.T) {
	handler, st, _ := newWindow(t)
	ctx := context.Background()
	gone := store.Party{Host: "claude", Session: "cccccccc-chat-gone"}
	st.Touch(ctx, gone, "/work/elsewhere", "desk-1", "running")
	st.Exec(ctx, `UPDATE presence SET last_seen_ms = last_seen_ms - ? WHERE session = ?`, 5*24*3600*1000, gone.Session)
	st.CreatePlainRequest(ctx, gone, frontend, "/work/elsewhere", "From a chat that is gone.", nil, store.OnReplyHold)
	_, body := get(t, handler, "GET", "127.0.0.1:4000", "/secret-part/")
	if !strings.Contains(body, "1 Claude chats that were not seen running lately") {
		t.Error("the forgotten chat is counted")
	}
	if strings.Count(body, `class="card chat"`) != 3 {
		t.Errorf("three chats are listed, found %d", strings.Count(body, `class="card chat"`))
	}
	if !strings.Contains(body, `Claude chat in elsewhere<span class="arrow">→</span>Frontend`) {
		t.Error("a message from it still says where it came from")
	}
}
