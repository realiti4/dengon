package server

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/realiti4/dengon/internal/claude"
	"github.com/realiti4/dengon/internal/store"
)

// allow stands in for the user typing `dengon start allow` in a terminal.
func allow(t *testing.T, c *chat, folder, mode string) {
	t.Helper()
	if err := c.store.AllowStart(context.Background(), canonical(folder), mode); err != nil {
		t.Fatal(err)
	}
}

func has(t *testing.T, what, text string, wants ...string) {
	t.Helper()
	for _, want := range wants {
		if !strings.Contains(text, want) {
			t.Fatalf("%s lacks %q:\n%s", what, want, text)
		}
	}
}

// The user says "hand this to the forecast project and start a session for
// it". Nothing happens in a folder they have not allowed. In one they have,
// a session is started that is told which request to take and nothing of
// what the request says; the sender can see that it was started, whether it
// took the request, and when it waits for the user.
func TestASessionIsStartedForAHandoff(t *testing.T) {
	db := filepath.Join(t.TempDir(), "dengon.db")
	projects := t.TempDir()
	folder := filepath.Join(projects, "forecast")
	mkdir(t, folder)
	where := canonical(folder)
	sender := connectIn(t, db, "claude", "aaaaaaaa-chat-shop", "/work/shop")
	sender.sessions = []claude.Session{{SessionID: sender.party.Session, Kind: claude.Interactive, Status: "busy", Folder: "/work/shop"}}
	ctx := context.Background()
	const body = "Run the backtest for stage 2."
	ask := map[string]any{"to": folder, "body": body, "on_reply": "wake", "start": true, "model": "opus", "effort": "High"}

	// Not allowed: nothing is stored, and the agent is given the command to
	// show the user, for the folder and for the folder the projects are in.
	refusal := sender.refused("ask", ask)
	has(t, "the refusal", refusal,
		"Sessions may not be started in "+where,
		"Nothing was stored and nothing was sent",
		"    dengon start allow "+where+"\n",
		"    dengon start allow "+canonical(projects)+"\n",
		"call `ask` again as before",
		"call it without `start`")
	if last := sender.calls[len(sender.calls)-1]; last["reason"] != "start_not_allowed" || last["start"] != true || last["names_model"] != true {
		t.Fatalf("the record of the refused call: %+v", last)
	}
	if requests, _, _ := sender.store.Counts(ctx); requests != 0 || len(sender.starts) != 0 {
		t.Fatalf("a start that is not allowed stores and starts nothing: %d requests, %d starts", requests, len(sender.starts))
	}

	// The user allows the folder their projects are in, once.
	allow(t, sender, projects, "auto")
	report := sender.ok("ask", ask)
	id := idIn(t, report)
	if len(sender.starts) != 1 {
		t.Fatalf("want one session started, got %d", len(sender.starts))
	}
	started := sender.starts[0]
	name := "handoff from shop (" + id + ")"
	if started.Folder != where || started.Name != name || started.Model != "opus" || started.Effort != "high" || started.Mode != "auto" || started.Worktree ||
		strings.Join(started.AllowedTools, ",") != "mcp__dengon__read,mcp__dengon__reply" {
		t.Fatalf("the session was started with %+v", started)
	}
	has(t, "the opening prompt", started.Prompt, `request_id "`+id+`"`, "take set to true", "mcp__dengon__read", "mcp__dengon__reply", "Do not take it over", "say in the reply where the changes are")
	// How the session works is Claude Code's business: the tool adds no rule
	// of its own about git.
	for _, rule := range []string{"push", "commit", "Do not open", "do not ask", "Nobody is watching"} {
		if strings.Contains(started.Prompt, rule) {
			t.Fatalf("the opening prompt sets a rule of its own (%q):\n%s", rule, started.Prompt)
		}
	}
	if strings.Contains(started.Prompt, "backtest") {
		t.Fatalf("the message itself is never part of what a session is started with:\n%s", started.Prompt)
	}
	has(t, "the report", report,
		"is stored for the project folder "+where,
		`A Claude session was started in that folder for it, in the background: it is named "`+name+`" (id 5e55aa01), with the model opus, high effort, the permission mode auto.`,
		"That it was started is all that is known so far",
		"It works on the project's files directly, as a chat opened in that folder does.\n",
		"in the session history, under its name",
		"`claude attach 5e55aa01` opens it and `claude stop 5e55aa01` stops it",
		"Tell the user in one line that a session was started in that folder for it, and under which name, and that you will come back when the reply arrives")
	if strings.Contains(report, "tell a chat there to pick up the handoff") || strings.Contains(report, "seen running in that folder") {
		t.Fatalf("with a session started, the user is not sent to pick the handoff up:\n%s", report)
	}

	// Started and taken are two facts. So far only the first holds.
	status := sender.ok("read", map[string]any{"request_id": id})
	has(t, "the status before the session took it", status,
		`A Claude session was started for it at `, `named "`+name+`" (id 5e55aa01). It has not taken the request. Claude Code lists the session as at work.`)

	// The session takes the request under its own chat id and is at once
	// blocked on a permission, with nobody there.
	child := connectIn(t, db, "claude", sender.sessions[1].SessionID, folder)
	taken := child.ok("read", map[string]any{"request_id": id, "take": true})
	has(t, "what the session is given", taken, body, "This chat has taken request "+id)
	sender.sessions[1].State, sender.sessions[1].Status, sender.sessions[1].WaitingFor = "blocked", "waiting", "permission prompt"
	status = sender.ok("read", map[string]any{"request_id": id})
	has(t, "the status while it waits for the user", status,
		"It has taken the request. Claude Code lists the session as waiting for the user: permission prompt. It stays there until the user answers it. `claude attach 5e55aa01` in a terminal opens it. Tell the user.")

	// Its turn ends without a reply: said as it is.
	sender.sessions[1].State, sender.sessions[1].Status, sender.sessions[1].WaitingFor = "done", "idle", ""
	has(t, "the status after a turn without a reply", sender.ok("read", map[string]any{"request_id": id}),
		"Claude Code lists the session as done with its turn, and it has not replied. `claude attach 5e55aa01` in a terminal opens it. Tell the user.")

	// It replies, and the reply comes back like any other.
	child.ok("reply", map[string]any{"request_id": id, "body": "Stage 2 backtest is done: Sharpe 1.4."})
	if n := DeliverAnswers(ctx, sender.cfg); n != 1 || len(sender.inbox) != 1 || !strings.Contains(sender.inbox[0], "Sharpe 1.4") {
		t.Fatalf("the reply of a started session is posted into the asking chat: %d delivered, inbox %q", n, sender.inbox)
	}
	steps, _ := sender.store.Receipts(ctx, id)
	var states []string
	for _, step := range steps {
		states = append(states, step.State)
	}
	if got := strings.Join(states, ","); !strings.Contains(got, "submitted,session_started,taken") {
		t.Fatalf("the request's own record has the start as one step, in order: %s", got)
	}
}

// idOfAsk is the id of the request an ask made earlier, found by asking the
// same again: the same request comes back and nothing is sent.
func idOfAsk(t *testing.T, c *chat, ask map[string]any) string {
	t.Helper()
	text := c.ok("ask", ask)
	const marker = "This is the same request as "
	at := strings.Index(text, marker)
	if at < 0 {
		t.Fatalf("the repeated ask did not come back to its request:\n%s", text)
	}
	return text[at+len(marker) : at+len(marker)+16]
}

func mkdir(t *testing.T, path string) {
	t.Helper()
	if err := os.MkdirAll(path, 0o755); err != nil {
		t.Fatal(err)
	}
}

// What a call that asks for a start may not be, each refused before anything
// is stored.
func TestWhatCannotBeStarted(t *testing.T) {
	db := filepath.Join(t.TempDir(), "dengon.db")
	folder := t.TempDir()
	sender := connectIn(t, db, "claude", "aaaaaaaa-chat-shop", "/work/shop")
	other := connectIn(t, db, "claude", "bbbbbbbb-chat-other", "/work/other")
	ctx := context.Background()
	if err := other.store.Touch(ctx, other.party, "/work/other", "desk-1", "running"); err != nil {
		t.Fatal(err)
	}
	allow(t, sender, folder, "")
	for reason, args := range map[string]map[string]any{
		"start_without_folder":        {"to": other.party.String(), "body": "x", "start": true},
		"start_options_without_start": {"to": folder, "body": "x", "model": "opus"},
		"invalid_model":               {"to": folder, "body": "x", "start": true, "model": "--dangerously-skip-permissions"},
		"invalid_effort":              {"to": folder, "body": "x", "start": true, "effort": "extreme"},
		"note_to_folder":              {"to": folder, "body": "x", "start": true, "on_reply": "none"},
	} {
		sender.refused("ask", args)
		if last := sender.calls[len(sender.calls)-1]; last["reason"] != reason {
			t.Fatalf("want the refusal %s, got %+v", reason, last)
		}
	}

	// A session that runs in the background has no sessions started.
	sender.sessions = []claude.Session{{ID: "aaaaaaaa", SessionID: sender.party.Session, Kind: claude.Background, Status: "busy"}}
	has(t, "the refusal of a background session", sender.refused("ask", map[string]any{"to": folder, "body": "x", "start": true}),
		"itself a session that runs in the background", "Nothing was stored", "Without `start` the message waits in the folder")
	sender.sessions = nil

	// Without Claude Code's list the tool cannot see what runs, and starts nothing.
	sender.sessionsDown = true
	has(t, "the refusal without the list", sender.refused("ask", map[string]any{"to": folder, "body": "x", "start": true}),
		"list of sessions could not be read", "no such command", "Nothing was stored")
	sender.sessionsDown = false

	if requests, _, _ := sender.store.Counts(ctx); requests != 0 || len(sender.starts) != 0 {
		t.Fatalf("refused calls store and start nothing: %d requests, %d starts", requests, len(sender.starts))
	}

	// A Codex chat can ask for a session as well: what is started is a
	// Claude session either way.
	codexChat := connect(t, db, "codex", "thread-shop")
	codexChat.ok("ask", map[string]any{"to": folder, "body": "From Codex.", "start": true})
	if len(codexChat.starts) != 1 || codexChat.starts[0].Mode != "" || codexChat.starts[0].Model != "" {
		t.Fatalf("a Codex chat's start, with nothing set: %+v", codexChat.starts)
	}
}

// A request has one session, however often it is asked for, and a start
// that Claude Code refused leaves a handoff that waits like any other and
// can be started once the cause is dealt with.
func TestOneSessionForARequest(t *testing.T) {
	db := filepath.Join(t.TempDir(), "dengon.db")
	folder := t.TempDir()
	where := canonical(folder)
	sender := connectIn(t, db, "claude", "aaaaaaaa-chat-shop", "/work/shop")
	ctx := context.Background()
	allow(t, sender, folder, "")
	ask := map[string]any{"to": folder, "body": "Run the backtest.", "start": true}

	// Claude Code refuses: the folder was never trusted.
	sender.startFails = errors.New("Workspace not trusted. Run `claude` in that folder once and accept the trust prompt, then retry.")
	report := sender.ok("ask", ask)
	id := idIn(t, report)
	has(t, "the report of a refused start", report,
		"is stored for the project folder "+where,
		"No session was started: Claude Code refused. It said: Workspace not trusted.",
		"The request waits in the folder like any handoff",
		"calling `ask` again with the same text and `start`, within 10 minutes, starts a session for this same request",
		"Tell the user in one line why no session was started, and that the handoff waits in that folder")
	if waiting, _ := sender.store.WaitingFor(ctx, where); len(waiting) != 1 || waiting[0].ID != id {
		t.Fatalf("the request waits in its folder after a refused start: %+v", waiting)
	}
	status := sender.ok("read", map[string]any{"request_id": id})
	has(t, "the status after a refused start", status, "It waits in that folder and no chat has taken it yet")
	if !strings.HasSuffix(status, "A session was asked for and none was started: Workspace not trusted. Run `claude` in that folder once and accept the trust prompt, then retry.") {
		t.Fatalf("the status ends with why no session was started, in Claude Code's words:\n%s", status)
	}

	// The user trusts the folder; the same call now starts the session, for
	// the same request.
	sender.startFails = nil
	again := sender.ok("ask", ask)
	if len(sender.starts) != 2 {
		t.Fatalf("the retry starts a session: %d starts\n%s", len(sender.starts), again)
	}
	has(t, "the report of the retry", again, "This is the same request as "+id, "Nothing new was sent", "A Claude session was started in that folder for it",
		"Tell the user in one line that a session was started in that folder for it")
	if strings.Contains(again, "tells that chat to pick it up") {
		t.Fatalf("once a session was started, the user is not sent to pick the handoff up:\n%s", again)
	}

	// Asked a third time: the session it has is reported, and none is started.
	third := sender.ok("ask", ask)
	if len(sender.starts) != 2 {
		t.Fatalf("a request that has its session gets no second one: %d starts", len(sender.starts))
	}
	has(t, "the report of a repeated call", third, "This is the same request as "+id, "A Claude session was started for it at", "(id 5e55aa02)")
	if requests, _, _ := sender.store.Counts(ctx); requests != 1 {
		t.Fatalf("want one request in all, found %d", requests)
	}

	// A chat that a person opened in the folder takes the handoff before
	// the session does. The session is then told so and has nothing to take.
	human := connectIn(t, db, "claude", "cccccccc-chat-forecast", folder)
	human.ok("read", map[string]any{"request_id": id, "take": true})
	child := connectIn(t, db, "claude", sender.sessions[0].SessionID, folder)
	has(t, "what the session is told when it lost", child.refused("read", map[string]any{"request_id": id, "take": true}), "was taken by", "it was not taken again")
	has(t, "the status when another chat took it", sender.ok("read", map[string]any{"request_id": id}),
		"The request was taken by another chat (claude:cccccccc-chat-forecast), not by that session.")
	// Asking for a session once a chat has it starts none.
	has(t, "the report once a chat has it", sender.ok("ask", ask), "No session was started for it: a chat has taken it already.")
	if len(sender.starts) != 2 {
		t.Fatalf("no session is started for a request a chat holds: %d starts", len(sender.starts))
	}
}

// Claude Code is asked and does not answer in time. Whether a session exists
// is then not known, and it is not asked for a second time by itself; what
// Claude Code lists settles it.
func TestAStartWhoseOutcomeIsNotKnown(t *testing.T) {
	db := filepath.Join(t.TempDir(), "dengon.db")
	folder := t.TempDir()
	sender := connectIn(t, db, "claude", "aaaaaaaa-chat-shop", "/work/shop")
	ctx := context.Background()
	allow(t, sender, folder, "")
	sender.startFails = claude.ErrOutcomeUnknown
	first := map[string]any{"to": folder, "body": "First.", "start": true}
	report := sender.ok("ask", first)
	id := idIn(t, report)
	has(t, "the report", report, "whether one was started is not known", "not asked for again by itself")
	sender.startFails = nil

	// Asked again right away: nothing is started.
	has(t, "the repeated call", sender.ok("ask", first), "A session is being started for it", "not recorded yet")
	if len(sender.starts) != 1 {
		t.Fatalf("a start of unknown outcome is not repeated: %d starts", len(sender.starts))
	}

	// The session did start: Claude Code lists it under the name it was given.
	sender.sessions = []claude.Session{{ID: "5e55aaaa", SessionID: "5e55aaaa-1", Name: sender.starts[0].Name, Kind: claude.Background, State: "done", Status: "idle"}}
	has(t, "the status once the list shows it", sender.ok("read", map[string]any{"request_id": id}),
		"A Claude session was started for it", "(id 5e55aaaa)", "done with its turn, and it did not take the request")

	// A second one, which never started: a minute on, the list has no such
	// session, and the request can be given a new start.
	sender.startFails = claude.ErrOutcomeUnknown
	second := map[string]any{"to": folder, "body": "Second.", "start": true}
	other := idIn(t, sender.ok("ask", second))
	sender.startFails = nil
	if _, err := sender.store.Exec(ctx, `UPDATE launches SET created_ms = created_ms - ? WHERE request_id = ?`, (2 * store.StartingFor).Milliseconds(), other); err != nil {
		t.Fatal(err)
	}
	has(t, "the status once the list lacks it", sender.ok("read", map[string]any{"request_id": other}),
		"A session was asked for and none was started", "Claude Code lists no session of that name")
	has(t, "the new start", sender.ok("ask", second), "A Claude session was started in that folder for it")
	if len(sender.starts) != 3 {
		t.Fatalf("a start that came to nothing can be made again: %d starts", len(sender.starts))
	}
}

// Only so many started sessions are at work at once. One that has finished
// its turn, or that Claude Code no longer lists, takes no place; and a call
// that repeats a request which has its session is answered with that
// session, never with the limit.
func TestTheLimitOnStartedSessions(t *testing.T) {
	db := filepath.Join(t.TempDir(), "dengon.db")
	folder := t.TempDir()
	sender := connectIn(t, db, "claude", "aaaaaaaa-chat-shop", "/work/shop")
	second := connectIn(t, db, "claude", "bbbbbbbb-chat-billing", "/work/billing")
	ctx := context.Background()
	allow(t, sender, folder, "")
	// Both chats see the same computer.
	share := func() { second.sessions = append([]claude.Session(nil), sender.sessions...) }

	// Two from one chat and one from another. A chat's own limit of three
	// plain requests in ten minutes is a different one, kept as before.
	var asks []map[string]any
	for i := 0; i < 2; i++ {
		asks = append(asks, map[string]any{"to": folder, "body": "Task " + string(rune('A'+i)) + ".", "start": true})
		sender.ok("ask", asks[i])
	}
	share()
	second.ok("ask", map[string]any{"to": folder, "body": "Task C.", "start": true})
	sender.sessions = append(sender.sessions, second.sessions[2])
	share()

	// A fourth is refused, by either chat, and nothing is stored for it.
	refusal := second.refused("ask", map[string]any{"to": folder, "body": "Task D.", "start": true})
	has(t, "the refusal at the limit", refusal, "3 started sessions are at work, which is the limit. Nothing was stored.",
		`- "handoff from shop (`, `- "handoff from billing (`, "(id 5e55aa01), in "+canonical(folder)+", at work", "`claude stop`")
	if last := second.calls[len(second.calls)-1]; last["reason"] != "start_limit" {
		t.Fatalf("the record of the refusal: %+v", last)
	}
	if requests, _, _ := sender.store.Counts(ctx); requests != 3 {
		t.Fatalf("a start over the limit stores nothing: %d requests", requests)
	}

	// The first request asked for again, at the limit: its own session is
	// one of the three, and the answer is that session.
	has(t, "a repeated call at the limit", sender.ok("ask", asks[0]), "This is the same request", "A Claude session was started for it at")
	if len(sender.starts) != 2 {
		t.Fatalf("no session was started by the repeated call: %d", len(sender.starts))
	}

	// A session that waits for the user still holds its place.
	sender.sessions[0].State, sender.sessions[0].Status, sender.sessions[0].WaitingFor = "blocked", "waiting", "permission prompt"
	share()
	has(t, "the refusal while one waits", second.refused("ask", map[string]any{"to": folder, "body": "Task D.", "start": true}),
		"waiting for the user: permission prompt")

	// The user stops it. Claude Code then gives it no status, only the
	// state "stopped": a place is free, and the sender is told it stopped.
	sender.sessions[0].State, sender.sessions[0].Status, sender.sessions[0].WaitingFor = "stopped", "", ""
	share()
	second.ok("ask", map[string]any{"to": folder, "body": "Task D.", "start": true})
	if len(second.starts) != 2 {
		t.Fatalf("with a place free, a session is started: %d", len(second.starts))
	}
	sender.sessions = append(sender.sessions, second.sessions[3])
	has(t, "the status of a stopped session", sender.ok("read", map[string]any{"request_id": idOfAsk(t, sender, asks[0])}),
		"Claude Code lists the session as stopped. `claude attach 5e55aa01` in a terminal opens it. Tell the user.")
	share()
	has(t, "the refusal with three at work again", second.refused("ask", map[string]any{"to": folder, "body": "Task E.", "start": true}), "3 started sessions are at work")

	// One finishes its turn, and one is removed from Claude Code's list
	// long after it was started: two places are free, and no more.
	sender.sessions[1].State, sender.sessions[1].Status = "done", "idle"
	if _, err := sender.store.Exec(ctx, `UPDATE launches SET created_ms = created_ms - ?`, (2 * store.StartingFor).Milliseconds()); err != nil {
		t.Fatal(err)
	}
	sender.sessions = append(sender.sessions[:2], sender.sessions[3:]...)
	sender.ok("ask", map[string]any{"to": folder, "body": "Task E.", "start": true})
	share()
	second.ok("ask", map[string]any{"to": folder, "body": "Task F.", "start": true})
	has(t, "the refusal once those two places are taken", second.refused("ask", map[string]any{"to": folder, "body": "Task G.", "start": true}), "3 started sessions are at work")
	gone, _, _ := sender.store.LaunchOf(ctx, idOfAsk(t, second, map[string]any{"to": folder, "body": "Task C.", "start": true}))
	if gone.Live != store.LiveGone {
		t.Fatalf("a session Claude Code no longer lists is recorded as gone: %+v", gone)
	}
}

// A started session works on the project's files, as the chat the user would
// have opened there does. It works in a git worktree of its own only when
// that is asked for. When other sessions are at work in the folder at that
// moment, the sender is told, since they share the files.
func TestWhereAStartedSessionWorks(t *testing.T) {
	db := filepath.Join(t.TempDir(), "dengon.db")
	folder := t.TempDir()
	where := canonical(folder)
	sender := connectIn(t, db, "claude", "aaaaaaaa-chat-shop", folder)
	allow(t, sender, folder, "")
	sender.sessions = []claude.Session{
		{SessionID: sender.party.Session, Kind: claude.Interactive, Status: "busy", Folder: folder, Name: "the sender itself"},
		{SessionID: "bbbbbbbb-1", Kind: claude.Interactive, Status: "idle", Folder: folder, Name: "open, doing nothing"},
		{SessionID: "cccccccc-1", Kind: claude.Interactive, Status: "busy", Folder: "/work/elsewhere", Name: "at work in another project"},
	}

	// Nobody else is at work there: nothing is said about other sessions.
	report := sender.ok("ask", map[string]any{"to": folder, "body": "Task A.", "start": true})
	if sender.starts[0].Worktree {
		t.Fatal("left to itself, a started session works on the project's files")
	}
	has(t, "the report", report, "It works on the project's files directly, as a chat opened in that folder does.\n")
	if strings.Contains(report, "at work in that folder right now") || strings.Contains(report, "worktree of its own under") {
		t.Fatalf("with nobody else at work there, nothing is said of other sessions or of a worktree:\n%s", report)
	}

	// A chat is at work in that folder, and so is the session just started.
	sender.sessions = append(sender.sessions, claude.Session{SessionID: "dddddddd-1", Kind: claude.Interactive, Status: "busy", Folder: where, Name: "Stage 1 backtest"})
	report = sender.ok("ask", map[string]any{"to": folder, "body": "Task B.", "start": true})
	has(t, "the report beside sessions at work", report,
		`It works on the project's files directly, as a chat opened in that folder does. 2 other Claude sessions are at work in that folder right now, among them "handoff from `,
		`"Stage 1 backtest", on the same files. Say so to the user in the same line. A session started with `+"`worktree`"+` set keeps to a git worktree of its own instead.`)

	// Asked for: a worktree of its own. The others are then no concern.
	report = sender.ok("ask", map[string]any{"to": folder, "body": "Task C.", "start": true, "worktree": true})
	if !sender.starts[2].Worktree {
		t.Fatal("asked for, the session is started to work in a worktree of its own")
	}
	has(t, "the report of a session that works apart", report,
		"It makes its edits in a git worktree of its own under `.claude/worktrees/` in that project, on a branch, and leaves the project's files as they are.",
		"commit its work there and, when the repository has a remote, push that branch", "Its reply says where its changes are.")
	if strings.Contains(report, "at work in that folder right now") || strings.Contains(report, "on the project's files directly") {
		t.Fatalf("a session that works apart shares no files:\n%s", report)
	}
	if last := sender.calls[len(sender.calls)-1]; last["worktree"] != true || last["start"] != true {
		t.Fatalf("the record of the call: %+v", last)
	}

	// It says how a started session works, so it needs a start.
	sender.refused("ask", map[string]any{"to": folder, "body": "Task D.", "worktree": true})
	if last := sender.calls[len(sender.calls)-1]; last["reason"] != "start_options_without_start" {
		t.Fatalf("the record of the refusal: %+v", last)
	}
}

// What a started session is called says where the handoff comes from and
// carries the request's id.
func TestTheNameOfAStartedSession(t *testing.T) {
	for project, want := range map[string]string{
		"/work/shop": "handoff from shop (0123456789abcdef)",
		"":           "handoff (0123456789abcdef)",
		"/":          "handoff (0123456789abcdef)",
	} {
		if got := sessionName(store.Request{ID: "0123456789abcdef", Project: project}); got != want {
			t.Fatalf("for the project %q want %q, got %q", project, want, got)
		}
	}
	for path, want := range map[string]string{
		"/home/u/apps":      "/home/u/apps",
		"/home/u/my apps":   "'/home/u/my apps'",
		"/home/u/it's here": `'/home/u/it'\''s here'`,
	} {
		if got := shellQuote(path); got != want {
			t.Fatalf("for %q want %s, got %s", path, want, got)
		}
	}
	if time.Minute != store.StartingFor {
		t.Fatalf("the reports say \"a minute\" for store.StartingFor, which is now %s", store.StartingFor)
	}
}
