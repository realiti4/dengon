package server

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/realiti4/dengon/internal/claude"
	"github.com/realiti4/dengon/internal/store"
)

// chat is one agent chat talking to its own MCP server, the way an editor
// would: a fresh server process per chat, all sharing one database file.
type chat struct {
	t       *testing.T
	session *mcp.ClientSession
	store   *store.Store
	meta    mcp.Meta
	party   store.Party
	// queue stands in for `codex queue`. Left nil, sending fails, which the
	// storage tests do not mind: a request is stored either way.
	queue func(thread, message string) (string, error)
	// inbox collects what was posted into this chat; inboxDown makes posting fail.
	inbox     []string
	inboxDown bool
	cfg       Config
	// reviewersUnseen stops the harness from reporting the named reviewer.
	reviewersUnseen bool
	// titles are the chat titles the pretend Codex knows, by chat id.
	titles map[string]string
	// goAheads are the codes of the go-aheads given in this chat and not yet
	// carried by a request, oldest first.
	goAheads []string
	// tabTitles are the titles the pretend Claude Code shows on chat tabs,
	// by chat id.
	tabTitles map[string]string
	// calls collects the record the tool keeps of each call.
	calls []map[string]any
	// sessions is what the pretend Claude Code lists, and starts collects the
	// sessions it was asked to start. A started session joins the list as a
	// background session at work. sessionsDown makes the list unreadable;
	// startFails makes Claude Code refuse, or not answer in time.
	sessions     []claude.Session
	starts       []claude.StartOptions
	sessionsDown bool
	startFails   error
}

// connect starts a server for one chat. For Claude the chat id arrives in the
// server's environment; for Codex it arrives with every call.
func connect(t *testing.T, dbPath, host, chatID string) *chat {
	t.Helper()
	return connectIn(t, dbPath, host, chatID, "/project")
}

// connectIn is connect for a chat working in a real project folder.
func connectIn(t *testing.T, dbPath, host, chatID, project string) *chat {
	t.Helper()
	st, err := store.Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	env := map[string]string{}
	var meta mcp.Meta
	if host == "claude" {
		env["CLAUDE_CODE_SESSION_ID"] = chatID
	} else {
		meta = mcp.Meta{"threadId": chatID}
	}
	c := &chat{t: t, store: st, meta: meta, party: store.Party{Host: host, Session: chatID}}
	cfg := Config{
		Host: host, Store: st, Getenv: func(k string) string { return env[k] }, Project: project, Version: "test",
		Queue: func(ctx context.Context, thread, message string) (string, error) {
			if c.queue == nil {
				return "", errors.New("no codex in this test")
			}
			return c.queue(thread, message)
		},
		DataDir: filepath.Join(filepath.Dir(dbPath), "data"),
		Machine: "desk-1",
		Titles: func(ctx context.Context, threads []string) map[string]string {
			found := map[string]string{}
			for _, thread := range threads {
				if title, ok := c.titles[thread]; ok {
					found[thread] = title
				}
			}
			return found
		},
		ClaudeTitle: func(project, session string) string { return c.tabTitles[session] },
		Trace:       func(record map[string]any) { c.calls = append(c.calls, record) },
		Post: func(text string) error {
			if c.inboxDown {
				return errors.New("the chat is closed")
			}
			c.inbox = append(c.inbox, text)
			return nil
		},
		Sessions: func(ctx context.Context) ([]claude.Session, error) {
			if c.sessionsDown {
				return nil, errors.New("`claude agents` failed: no such command")
			}
			return append([]claude.Session(nil), c.sessions...), nil
		},
		Start: func(ctx context.Context, opts claude.StartOptions) (string, error) {
			c.starts = append(c.starts, opts)
			if c.startFails != nil {
				return "", c.startFails
			}
			// An id of its own for every session on the pretend computer:
			// the chat that asked marks it, then the count of its starts.
			mark := "10"
			if len(chatID) >= 2 && strings.Trim(chatID[:2], "0123456789abcdef") == "" {
				mark = chatID[:2]
			}
			id := fmt.Sprintf("5e55%s%02d", mark, len(c.starts))
			c.sessions = append(c.sessions, claude.Session{ID: id, SessionID: id + "-0000-4000-8000-000000000000", Name: opts.Name, Folder: opts.Folder, Kind: claude.Background, State: "working", Status: "busy"})
			return id, nil
		},
	}
	c.cfg = cfg
	srv := New(cfg)
	serverSide, clientSide := mcp.NewInMemoryTransports()
	ctx := context.Background()
	if _, err := srv.Connect(ctx, serverSide, nil); err != nil {
		t.Fatal(err)
	}
	session, err := mcp.NewClient(&mcp.Implementation{Name: "test-editor", Version: "0"}, nil).Connect(ctx, clientSide, nil)
	if err != nil {
		t.Fatal(err)
	}
	c.session = session
	t.Cleanup(c.close)
	return c
}

// close ends the chat: its server and its database handle go away.
func (c *chat) close() {
	if c.session != nil {
		c.session.Close()
		c.session = nil
		c.store.Close()
	}
}

// authorise stands in for the human running the review command in this chat.
// It returns the go-ahead's code, which the command prints for the agent.
func (c *chat) authorise() string {
	c.t.Helper()
	grant, err := c.store.AddGrant(context.Background(), c.party, "test")
	if err != nil {
		c.t.Fatal(err)
	}
	c.goAheads = append(c.goAheads, grant.ID)
	return grant.ID
}

func (c *chat) call(tool string, args map[string]any) (string, bool) {
	c.t.Helper()
	// A reviewer has to be a chat its own editor has reported. Most tests are
	// about something else, so the harness reports the named chat for them.
	if to, ok := args["to"].(string); ok && tool == "ask" && !c.reviewersUnseen {
		if party, err := store.ParseParty(to); err == nil && party.Host == "codex" {
			c.store.Touch(context.Background(), party, c.cfg.Project, "desk-1", "test")
		}
	}
	// The review command tells the agent to pass the go-ahead's code. A test
	// that asks after the command was run, and says nothing else about the
	// call, stands for the agent carrying out that command. A test that
	// states go_ahead or on_reply itself, even as "", is sent as written.
	_, statedCode := args["go_ahead"]
	_, statedReply := args["on_reply"]
	carried := tool == "ask" && !statedCode && !statedReply && len(c.goAheads) > 0
	if carried {
		following := map[string]any{"go_ahead": c.goAheads[0]}
		for key, value := range args {
			following[key] = value
		}
		args = following
	}
	result, err := c.session.CallTool(context.Background(), &mcp.CallToolParams{Meta: c.meta, Name: tool, Arguments: args})
	if err != nil {
		c.t.Fatalf("%s: %v", tool, err)
	}
	var out []string
	for _, part := range result.Content {
		if text, ok := part.(*mcp.TextContent); ok {
			out = append(out, text.Text)
		}
	}
	if carried && !result.IsError {
		c.goAheads = c.goAheads[1:] // the request took the go-ahead with it
	}
	return strings.Join(out, "\n"), result.IsError
}

func (c *chat) ok(tool string, args map[string]any) string {
	c.t.Helper()
	text, isError := c.call(tool, args)
	if isError {
		c.t.Fatalf("%s failed: %s", tool, text)
	}
	return text
}

func (c *chat) refused(tool string, args map[string]any) string {
	c.t.Helper()
	text, isError := c.call(tool, args)
	if !isError {
		c.t.Fatalf("%s should have been refused, got: %s", tool, text)
	}
	return text
}

var requestID = regexp.MustCompile(`(?i)request ([0-9a-z]{16})`)

func idIn(t *testing.T, text string) string {
	t.Helper()
	m := requestID.FindStringSubmatch(text)
	if m == nil {
		t.Fatalf("no request id in: %s", text)
	}
	return m[1]
}

// Claude asks and its chat is closed.
// A reviewer stores an answer while Claude is closed. The resumed Claude chat
// gets that exact answer from `read` with no id supplied. A second chat in the
// same project gets nothing. The store holds one request.
func TestM1RecoveryAfterTheAskingChatIsClosed(t *testing.T) {
	db := filepath.Join(t.TempDir(), "dengon.db")
	const answer = "Start with step one.\n\n| keep | the order |\n|---|---|\n\nAnd tighten the recovery test: \"quotes\", <tags> and ünïcode must survive."

	asker := connect(t, db, "claude", "claude-chat-1")
	asker.authorise()
	id := idIn(t, asker.ok("ask", map[string]any{"to": "codex:thread-r", "body": "Is the plan sound?"}))
	asker.close()

	reviewer := connect(t, db, "codex", "thread-r")
	reviewer.ok("reply", map[string]any{"request_id": id, "body": answer})
	reviewer.close()

	// A second chat in the same project asks first, while the answer is still
	// waiting. It must get nothing, by a plain read or by guessing the id, and
	// its attempt must not use the answer up.
	other := connect(t, db, "claude", "claude-chat-2")
	if text := other.ok("read", nil); !strings.Contains(text, "Nothing is waiting") {
		t.Fatalf("a second chat must get nothing, got:\n%s", text)
	}
	other.refused("read", map[string]any{"request_id": id})

	resumed := connect(t, db, "claude", "claude-chat-1") // same chat id, new process
	got := resumed.ok("read", nil)
	if !strings.Contains(got, "----------\n"+answer+"\n----------") {
		t.Fatalf("resumed chat did not get the exact answer:\n%s", got)
	}
	if !strings.Contains(got, id) || !strings.Contains(got, "Is the plan sound?") {
		t.Fatalf("the answer must come with its request id and original question:\n%s", got)
	}
	if !strings.Contains(got, "codex:thread-r") {
		t.Fatalf("the answer must say who wrote it:\n%s", got)
	}

	// Shown once: a second plain read has nothing new and does not repeat the
	// answer. It does name the request, so that an answer which was handed over
	// but never reached the screen can still be found without knowing its id.
	again := resumed.ok("read", nil)
	if !strings.Contains(again, "Nothing is waiting") || strings.Contains(again, answer) {
		t.Fatalf("an answer already shown must not be pending again:\n%s", again)
	}
	if !strings.Contains(again, id) || !strings.Contains(again, "Is the plan sound?") {
		t.Fatalf("a plain read must still point at the answer already handed over:\n%s", again)
	}
	// The second chat is still told nothing about it.
	if text := other.ok("read", nil); strings.Contains(text, id) {
		t.Fatalf("another chat must not be told about this chat's earlier answers:\n%s", text)
	}
	if text := resumed.ok("read", map[string]any{"request_id": id}); !strings.Contains(text, answer) {
		t.Fatalf("the answer must stay readable by id:\n%s", text)
	}

	requests, answers, err := resumed.store.Counts(context.Background())
	if err != nil || requests != 1 || answers != 1 {
		t.Fatalf("store holds %d requests and %d answers (err %v), want 1 and 1", requests, answers, err)
	}
}

func TestReplyIsAcceptedOnlyFromTheAddressedChat(t *testing.T) {
	db := filepath.Join(t.TempDir(), "dengon.db")
	asker := connect(t, db, "claude", "claude-chat-1")
	asker.authorise()
	id := idIn(t, asker.ok("ask", map[string]any{"to": "codex:thread-r", "body": "question"}))

	stranger := connect(t, db, "codex", "thread-other")
	if text := stranger.refused("reply", map[string]any{"request_id": id, "body": "not mine"}); !strings.Contains(text, "different chat") {
		t.Fatalf("unexpected refusal text: %s", text)
	}
	asker.refused("reply", map[string]any{"request_id": id, "body": "answering my own question"})

	reviewer := connect(t, db, "codex", "thread-r")
	reviewer.refused("reply", map[string]any{"request_id": "0000000000000000", "body": "x"})
	reviewer.refused("reply", map[string]any{"request_id": id, "body": "   "})
	reviewer.ok("reply", map[string]any{"request_id": id, "body": "the answer"})
	if text := reviewer.ok("reply", map[string]any{"request_id": id, "body": "a second answer"}); !strings.Contains(text, "already has an answer") {
		t.Fatalf("a repeated reply must report the existing answer: %s", text)
	}
	if text := asker.ok("read", nil); !strings.Contains(text, "the answer") || strings.Contains(text, "a second answer") {
		t.Fatalf("the first answer must stand:\n%s", text)
	}
}

func TestAskIsRefusedWhenItCannotBeAttributed(t *testing.T) {
	db := filepath.Join(t.TempDir(), "dengon.db")

	noID := connect(t, db, "claude", "") // the editor did not say which chat this is
	noID.refused("ask", map[string]any{"to": "codex:thread-r", "body": "question"})

	codexNoMeta := connect(t, db, "codex", "thread-r")
	codexNoMeta.meta = nil // a Codex call that carries no chat id
	codexNoMeta.refused("reply", map[string]any{"request_id": "0000000000000000", "body": "x"})

	asker := connect(t, db, "claude", "claude-chat-1")
	asker.authorise()
	asker.refused("ask", map[string]any{"to": "nobody", "body": "question"})
	asker.refused("ask", map[string]any{"to": "codex:thread-r", "body": "  "})
	asker.refused("ask", map[string]any{"to": "claude:claude-chat-1", "body": "asking myself"})

	if requests, _, _ := asker.store.Counts(context.Background()); requests != 0 {
		t.Fatalf("refused asks must store nothing, found %d", requests)
	}
	if n, _ := asker.store.UnusedGrants(context.Background(), asker.party); n != 1 {
		t.Fatalf("a refused ask must not spend the grant, %d left", n)
	}
}

func TestWaitingRequestIsListedUntilAnswered(t *testing.T) {
	db := filepath.Join(t.TempDir(), "dengon.db")
	asker := connect(t, db, "claude", "claude-chat-1")
	asker.acceptQueue()
	asker.authorise()
	id := idIn(t, asker.ok("ask", map[string]any{"to": "codex:thread-r", "body": "question"}))
	text := asker.ok("read", nil)
	if !strings.Contains(text, id) || !strings.Contains(text, "has not picked it up yet") {
		t.Fatalf("a waiting request must be listed as waiting:\n%s", text)
	}
	// Reading a waiting request does not use it up.
	if again := asker.ok("read", nil); !strings.Contains(again, "has not picked it up yet") {
		t.Fatalf("still waiting on a second read:\n%s", again)
	}
	// Once the reviewer's editor reports the request, the wording moves on.
	asker.store.AddReceipt(context.Background(), id, "presented", "turn:t-1")
	if got := asker.ok("read", nil); !strings.Contains(got, "has received it and has not answered yet") {
		t.Fatalf("a presented request must read as received:\n%s", got)
	}
}

func TestToolNamesAreTheFinalOnes(t *testing.T) {
	c := connect(t, filepath.Join(t.TempDir(), "dengon.db"), "claude", "claude-chat-1")
	list, err := c.session.ListTools(context.Background(), nil)
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, tool := range list.Tools {
		names = append(names, tool.Name)
	}
	sort.Strings(names)
	if got := strings.Join(names, ","); got != "ask,read,reply,who" {
		t.Fatalf("tool names changed: %s", got)
	}
}

// A review needs the human's go-ahead, and one go-ahead buys one
// review.
func TestAGoAheadBacksExactlyOneRequest(t *testing.T) {
	db := filepath.Join(t.TempDir(), "dengon.db")
	asker := connect(t, db, "claude", "claude-chat-1")
	ctx := context.Background()
	authorised := func(id string) bool {
		t.Helper()
		got, err := asker.store.Get(ctx, id)
		if err != nil {
			t.Fatal(err)
		}
		return got.Authorised
	}

	// Without the command, a request to be told is a plain one: it is stored,
	// and it is not marked as authorised by the user.
	plain := idIn(t, asker.ok("ask", map[string]any{"to": "codex:thread-r", "body": "first question", "on_reply": "wake"}))
	if authorised(plain) {
		t.Fatal("a request made without the command must not be recorded as authorised")
	}

	code := asker.authorise()
	ask := map[string]any{"to": "codex:thread-r", "body": "second question", "go_ahead": code}
	backed := idIn(t, asker.ok("ask", ask))
	if !authorised(backed) {
		t.Fatal("a request made under the go-ahead must be recorded as authorised")
	}
	if n, _ := asker.store.UnusedGrants(ctx, asker.party); n != 0 {
		t.Fatalf("the go-ahead must be spent, %d left", n)
	}
	// The same ask again is recognised as a retry and creates nothing new.
	if again := asker.ok("ask", ask); !strings.Contains(again, backed) || !strings.Contains(again, "same request") {
		t.Fatalf("a repeated ask must return the existing request:\n%s", again)
	}
	// One go-ahead backs one request. Its code buys nothing else, and the
	// next question is a plain one again.
	if text := asker.refused("ask", map[string]any{"to": "codex:thread-r", "body": "third question", "go_ahead": code}); !strings.Contains(text, "That go-ahead is not valid") || !strings.Contains(text, "Nothing was stored or sent") {
		t.Fatalf("a used go-ahead must be refused for another question:\n%s", text)
	}
	if third := idIn(t, asker.ok("ask", map[string]any{"to": "codex:thread-r", "body": "third question", "on_reply": "wake"})); authorised(third) {
		t.Fatal("one go-ahead must back one request only")
	}
	if requests, _, _ := asker.store.Counts(ctx); requests != 3 {
		t.Fatalf("three questions make three requests, found %d", requests)
	}

	// A go-ahead belongs to the chat it was given in.
	other := connect(t, db, "claude", "claude-chat-2")
	theirs := asker.authorise()
	other.refused("ask", map[string]any{"to": "codex:thread-r", "body": "question from another chat", "go_ahead": theirs})
	if fromOther := idIn(t, other.ok("ask", map[string]any{"to": "codex:thread-r", "body": "question from another chat", "on_reply": "wake"})); authorised(fromOther) {
		t.Fatal("another chat must not be able to use this chat's go-ahead")
	}
	if n, _ := asker.store.UnusedGrants(ctx, asker.party); n != 1 {
		t.Fatalf("the go-ahead must still be there for the chat it was given in, %d left", n)
	}
}

// accepted is a stand-in for Codex accepting a queued message. It records what
// was sent and to which chat.
type accepted struct{ thread, message string }

func (c *chat) acceptQueue() *[]accepted {
	var sent []accepted
	c.queue = func(thread, message string) (string, error) {
		sent = append(sent, accepted{thread, message})
		return "Queued message q-1 for thread " + thread + ".", nil
	}
	return &sent
}

// A review is queued for the reviewer, the report says exactly
// how far it got, and the reviewer named by the human becomes the default.
func TestAskQueuesForTheReviewerAndSaysHowFarItGot(t *testing.T) {
	db := filepath.Join(t.TempDir(), "dengon.db")
	asker := connect(t, db, "claude", "claude-chat-1")
	sent := asker.acceptQueue()

	asker.authorise()
	first := asker.ok("ask", map[string]any{"to": "codex:thread-r", "body": "Is the plan sound?"})
	id := idIn(t, first)
	if len(*sent) != 1 || (*sent)[0].thread != "thread-r" {
		t.Fatalf("want one message queued for thread-r, got %+v", *sent)
	}
	message := (*sent)[0].message
	for _, want := range []string{"[dengon request " + id + "]", "Is the plan sound?", "/project", "the user did not type this message", "final message"} {
		if !strings.Contains(message, want) {
			t.Fatalf("the message to the reviewer lacks %q:\n%s", want, message)
		}
	}
	// "Queued" is all that is claimed, and an unknown chat draws a warning.
	for _, want := range []string{"queued", "does not yet mean the reviewer has it"} {
		if !strings.Contains(first, want) {
			t.Fatalf("the report lacks %q:\n%s", want, first)
		}
	}
	if text := asker.ok("read", nil); !strings.Contains(text, "has not picked it up yet") {
		t.Fatalf("a queued request must read as queued, not as received:\n%s", text)
	}

	// The reviewer the human named is now this chat's default, and a chat
	// that was seen recently draws no warning.
	asker.store.Touch(context.Background(), store.Party{Host: "codex", Session: "thread-r"}, "/project", "desk-1", "UserPromptSubmit")
	asker.authorise()
	second := asker.ok("ask", map[string]any{"body": "And the tests?"})
	if len(*sent) != 2 || (*sent)[1].thread != "thread-r" {
		t.Fatalf("the second ask must go to the paired reviewer, got %+v", *sent)
	}
	if strings.Contains(second, "Warning") {
		t.Fatalf("a recently seen chat must not draw a warning:\n%s", second)
	}

	// A chat that has not been used for a while may not be open any more.
	asker.store.Exec(context.Background(), `UPDATE presence SET last_seen_ms = last_seen_ms - ?`, (2 * time.Hour).Milliseconds())
	asker.authorise()
	if third := asker.ok("ask", map[string]any{"body": "And the docs?"}); !strings.Contains(third, "Warning") || !strings.Contains(third, "waits until it is opened") {
		t.Fatalf("a chat last used hours ago must draw a warning:\n%s", third)
	}
}

func TestAskWithoutAPairShowsTheChatsAndSpendsNothing(t *testing.T) {
	db := filepath.Join(t.TempDir(), "dengon.db")
	asker := connect(t, db, "claude", "claude-chat-1")
	sent := asker.acceptQueue()
	ctx := context.Background()

	// A request needs no go-ahead, whatever is to happen on its answer. With
	// no reviewer chosen it is shown the chats to choose from, and says
	// nothing about a go-ahead, because there is none to speak of.
	for _, onReply := range []string{"", "hold", "wake"} {
		if text := asker.refused("ask", map[string]any{"body": "question", "on_reply": onReply}); !strings.Contains(text, "No reviewer is paired") || strings.Contains(text, "go-ahead") {
			t.Fatalf("a request without a pair must be asked to choose (on_reply %q):\n%s", onReply, text)
		}
	}
	asker.authorise()

	none := asker.refused("ask", map[string]any{"body": "question"})
	if !strings.Contains(none, "No other chat is known yet") || !strings.Contains(none, "a tab that is merely open is not seen") {
		t.Fatalf("with no chats seen, say so:\n%s", none)
	}

	asker.store.Touch(ctx, store.Party{Host: "codex", Session: "thread-older"}, "/project", "desk-1", "Stop")
	asker.store.Touch(ctx, store.Party{Host: "codex", Session: "thread-elsewhere"}, "/another-project", "desk-1", "Stop")
	asker.store.Touch(ctx, store.Party{Host: "codex", Session: "thread-newer"}, "/project", "desk-1", "Stop")
	list := asker.refused("ask", map[string]any{"body": "question"})
	newer, older := strings.Index(list, "codex:thread-newer"), strings.Index(list, "codex:thread-older")
	if newer < 0 || older < 0 || newer > older || strings.Contains(list, "thread-elsewhere") {
		t.Fatalf("want this project's chats, most recently used first, and no others:\n%s", list)
	}
	// Two chats fit "the reviewer" here, so the agent is to ask; it would
	// send without asking only where the user's words fit one chat alone.
	for _, want := range []string{"If their words fit one chat and no other, send to it without asking", "If they fit two or more, ask the user", "never by id"} {
		if !strings.Contains(list, want) {
			t.Fatalf("the list must say who decides, lacking %q:\n%s", want, list)
		}
	}
	// Each chat is described so that it can be recognised. A chat with no
	// name and no title is still listed, by editor and time, under its project.
	if !strings.Contains(list, "In this project (project):\n- no name · Codex chat · last seen ") || !strings.Contains(list, "\n  id codex:thread-newer") {
		t.Fatalf("each chat must be described by what is known of it:\n%s", list)
	}
	if !strings.Contains(list, "1 chat is not listed") {
		t.Fatalf("a Codex chat of another project with no name is counted, not listed:\n%s", list)
	}
	// With titles known, the title is shown, and the full id stays the address.
	asker.titles = map[string]string{"thread-newer": "Roadmap review", "thread-older": "Roadmap review"}
	titled := asker.refused("ask", map[string]any{"body": "question"})
	entry := "- no name · Codex chat · \"Roadmap review\" on its tab · last seen "
	if !strings.Contains(titled, entry) || strings.Count(titled, "Roadmap review") != 2 {
		t.Fatalf("the title must be shown, and two chats may share a title:\n%s", titled)
	}
	if !strings.Contains(titled, "or its id if it has no name") {
		t.Fatalf("the agent must be told to send to the id, not the title:\n%s", titled)
	}
	if len(*sent) != 0 {
		t.Fatalf("nothing may be sent before the user has chosen, got %+v", *sent)
	}
	if n, _ := asker.store.UnusedGrants(ctx, asker.party); n != 1 {
		t.Fatalf("the go-ahead must not be spent while choosing, %d left", n)
	}
	if requests, _, _ := asker.store.Counts(ctx); requests != 0 {
		t.Fatalf("nothing may be stored before the user has chosen, found %d", requests)
	}

	report := asker.ok("ask", map[string]any{"to": "codex:thread-newer", "body": "question"})
	if len(*sent) != 1 || (*sent)[0].thread != "thread-newer" {
		t.Fatalf("after the choice the request goes to the chosen chat, got %+v", *sent)
	}
	if !strings.Contains(report, `the Codex chat (codex:thread-newer, working in /project on desk-1, "Roadmap review" on its tab)`) || !strings.Contains(report, "tell the user which chat it went to") {
		t.Fatalf("the report must name the destination by title and id, and have the user told:\n%s", report)
	}
}

// A person names a chat one way and refers to it another: "the ticket 204
// session" for a chat called "ticket 204 reviewer". The tool does not guess
// from words that are close. It shows every chat with all it is known by, so
// that the asking agent can see which one the user means: both editors in one
// list, names and titles together, this project's chats first. And the report
// of a send says which chat it went to.
func TestOneListShowsEveryChatByNameAndTitle(t *testing.T) {
	db := filepath.Join(t.TempDir(), "dengon.db")
	asker := connectIn(t, db, "claude", "aaaaaaaa-chat-worker", "/work/shop")
	reviewer := connectIn(t, db, "codex", "thread-204", "/work/shop")
	sent := asker.acceptQueue()
	ctx := context.Background()
	touch := func(chat store.Party, project string) {
		t.Helper()
		if err := asker.store.Touch(ctx, chat, project, "desk-1", "running"); err != nil {
			t.Fatal(err)
		}
	}
	touch(asker.party, "/work/shop")
	touch(reviewer.party, "/work/shop")
	beside := store.Party{Host: "claude", Session: "bbbbbbbb-chat-beside"}
	billing := store.Party{Host: "claude", Session: "cccccccc-chat-billing"}
	touch(beside, "/work/shop")
	touch(billing, "/work/billing")
	touch(store.Party{Host: "codex", Session: "thread-elsewhere"}, "/work/billing")
	// The billing chat ran last week and the user named it then.
	asker.store.Exec(ctx, `UPDATE presence SET last_seen_ms = last_seen_ms - ? WHERE session = ?`, 7*24*3600*1000, billing.Session)
	asker.store.SetName(ctx, "Billing", billing)
	asker.titles = map[string]string{"thread-204": "Review the export fix"}
	asker.tabTitles = map[string]string{beside.Session: "Ticket 204 export page"}

	// The user names the Codex chat in that chat, in their own words.
	if text := reviewer.ok("who", map[string]any{"call_me": "ticket 204 reviewer"}); !strings.Contains(text, `now called "ticket 204 reviewer"`) {
		t.Fatalf("a Codex chat takes the name it is told:\n%s", text)
	}

	// The list the asking agent works from.
	list := asker.ok("who", nil)
	for _, want := range []string{
		"In this project (shop):",
		`- "ticket 204 reviewer" · Codex chat · "Review the export fix" on its tab · last seen `,
		"\n  id codex:thread-204",
		`- no name · Claude chat · "Ticket 204 export page" on its tab · seen running in the last three minutes` + "\n  id claude:bbbbbbbb-chat-beside",
		"In other projects:",
		`- "Billing" · Claude chat · in /work/billing · last seen running `,
		"1 chat is not listed",
		"If their words fit one chat and no other, send to it without asking",
	} {
		if !strings.Contains(list, want) {
			t.Fatalf("the list lacks %q:\n%s", want, list)
		}
	}
	here, other := strings.Index(list, "In this project (shop):"), strings.Index(list, "In other projects:")
	if named, unnamed, far := strings.Index(list, "codex:thread-204"), strings.Index(list, "bbbbbbbb-chat-beside"), strings.Index(list, "cccccccc-chat-billing"); !(here < named && here < unnamed && named < other && unnamed < other && other < far) {
		t.Fatalf("this project's chats come first, then the others:\n%s", list)
	}
	if strings.Contains(list, "thread-elsewhere") || strings.Contains(list, "id claude:aaaaaaaa-chat-worker") {
		t.Fatalf("an unnamed Codex chat of another project, and the asking chat itself, are not listed:\n%s", list)
	}
	if same := asker.ok("read", map[string]any{"chats": true}); same != list {
		t.Fatalf("both ways of listing the chats give the one list:\n%s", same)
	}

	// Part of a name finds nothing, and nothing is sent: the tool does not
	// choose between chats. But the refusal carries the same list, so the
	// agent sees the chat it was looking for.
	missed := asker.refused("ask", map[string]any{"to": "ticket 204", "body": "Look at the fix before it is pushed."})
	for _, want := range []string{`No chat is called "ticket 204", so nothing was sent`, `- "ticket 204 reviewer" · Codex chat · "Review the export fix" on its tab`} {
		if !strings.Contains(missed, want) {
			t.Fatalf("the refusal lacks %q:\n%s", want, missed)
		}
	}
	if requests, _, _ := asker.store.Counts(ctx); requests != 0 || len(*sent) != 0 {
		t.Fatalf("a name that is only close sends nothing: %d stored, %d sent", requests, len(*sent))
	}

	// With the name as the list shows it, in any case of its letters, it goes there, and the report says where.
	report := asker.ok("ask", map[string]any{"to": "Ticket 204 Reviewer", "body": "Look at the fix before it is pushed."})
	if len(*sent) != 1 || (*sent)[0].thread != "thread-204" {
		t.Fatalf("the request goes to the chat of that name, got %+v", *sent)
	}
	for _, want := range []string{`is stored for the Codex chat "ticket 204 reviewer" (codex:thread-204, working in /work/shop on desk-1, "Review the export fix" on its tab)`, "In your reply, tell the user which chat it went to, by its name or its title."} {
		if !strings.Contains(report, want) {
			t.Fatalf("the report lacks %q:\n%s", want, report)
		}
	}

	// The chat it reviews with is marked from then on, and a chat with two
	// names shows both.
	asker.store.SetName(ctx, "204", reviewer.party)
	if after := asker.ok("who", nil); !strings.Contains(after, `- "ticket 204 reviewer", "204" · Codex chat · "Review the export fix" on its tab · last seen `) || !strings.Contains(after, "· this chat's reviewer\n  id codex:thread-204") {
		t.Fatalf("a chat is shown with all its names, and the reviewer is marked:\n%s", after)
	}
	// A reviewer is shown wherever it works and whether or not it has a
	// name: it is where a question that names no chat goes.
	asker.store.SetPair(ctx, asker.party, store.Party{Host: "codex", Session: "thread-elsewhere"})
	if moved := asker.ok("who", nil); !strings.Contains(moved, "- no name · Codex chat · in /work/billing · last seen ") || !strings.Contains(moved, "· this chat's reviewer\n  id codex:thread-elsewhere") || strings.Contains(moved, "not listed") {
		t.Fatalf("this chat's reviewer is listed although it has no name and works elsewhere:\n%s", moved)
	}
	// The other side sees the asking chat the same way, as a chat of its project.
	if theirs := reviewer.ok("who", nil); !strings.Contains(theirs, "In this project (shop):") || !strings.Contains(theirs, "id claude:aaaaaaaa-chat-worker") || strings.Contains(theirs, "id codex:thread-204") {
		t.Fatalf("a Codex chat gets the same list, without itself:\n%s", theirs)
	}
}

func TestAFailedSendLosesNothingAndCanBeTriedAgain(t *testing.T) {
	db := filepath.Join(t.TempDir(), "dengon.db")
	asker := connect(t, db, "claude", "claude-chat-1")
	asker.authorise()
	ask := map[string]any{"to": "codex:thread-r", "body": "question"}

	asker.queue = func(thread, message string) (string, error) { return "", errors.New("codex is not installed") }
	failed := asker.ok("ask", ask)
	id := idIn(t, failed)
	if !strings.Contains(failed, "could NOT be queued") || !strings.Contains(failed, "Nothing is lost") {
		t.Fatalf("a failed send must be reported as failed:\n%s", failed)
	}
	if text := asker.ok("read", nil); !strings.Contains(text, "has not been sent") {
		t.Fatalf("an unsent request must read as unsent:\n%s", text)
	}

	sent := asker.acceptQueue()
	again := asker.ok("ask", ask) // no new go-ahead: it is the same request
	if idIn(t, again) != id || len(*sent) != 1 || !strings.Contains(again, "queued") {
		t.Fatalf("the same request must be sent on the second try:\n%s\nsent: %+v", again, *sent)
	}
	// Once queued, repeating it sends nothing more.
	if third := asker.ok("ask", ask); len(*sent) != 1 || !strings.Contains(third, "Nothing new was sent") {
		t.Fatalf("a queued request must not be sent twice:\n%s", third)
	}
	if requests, _, _ := asker.store.Counts(context.Background()); requests != 1 {
		t.Fatalf("one request in all, found %d", requests)
	}
}

// A Claude chat needs no name to be sent to: the sending agent picks it from
// the list by what the user said, and the user never has to go into that
// chat to name it. What is still refused is a chat nobody has seen, which
// would be an address made up, and a chat sending to itself.
func TestAClaudeChatNeedsNoNameToBeSentTo(t *testing.T) {
	db := filepath.Join(t.TempDir(), "dengon.db")
	asker := connect(t, db, "claude", "claude-chat-1")
	ctx := context.Background()
	code := asker.authorise()

	unseen := asker.refused("ask", map[string]any{"to": "claude:another-chat", "body": "question", "go_ahead": code})
	if !strings.Contains(unseen, "is not a Claude chat that Dengon has seen") {
		t.Fatalf("an unseen chat must be refused as unseen:\n%s", unseen)
	}
	if text := asker.refused("ask", map[string]any{"to": "claude:claude-chat-1", "body": "question"}); !strings.Contains(text, "cannot send to itself") {
		t.Fatalf("a chat must not send to itself:\n%s", text)
	}
	if n, _ := asker.store.UnusedGrants(ctx, asker.party); n != 1 {
		t.Fatalf("a refused ask must not spend the go-ahead, %d left", n)
	}
	if requests, _, _ := asker.store.Counts(ctx); requests != 0 {
		t.Fatalf("nothing may be stored, found %d", requests)
	}

	other := store.Party{Host: "claude", Session: "another-chat"}
	asker.store.Touch(ctx, other, "/work/frontend", "desk-1", "running")
	asker.tabTitles = map[string]string{other.Session: "Checkout redesign"}
	sent := asker.ok("ask", map[string]any{"to": "claude:another-chat", "body": "question", "on_reply": "hold"})
	if !strings.Contains(sent, `is stored for the Claude chat (claude:another-chat, working in /work/frontend on desk-1, "Checkout redesign" on its tab)`) || !strings.Contains(sent, "tell the user which chat it went to") {
		t.Fatalf("a chat that was seen is sent to by its id, and the report says which chat it was:\n%s", sent)
	}
	if names, _ := asker.store.NamesOf(ctx, other); len(names) != 0 {
		t.Fatalf("sending gives the chat no name: %q", names)
	}
	// The list tells the agent so, and no longer asks for a name.
	if list := asker.ok("who", nil); !strings.Contains(list, "A chat needs no name to be sent to") || strings.Contains(list, "also needs `name`") {
		t.Fatalf("the list must say that no name is needed:\n%s", list)
	}
}

// The answer arrives in the asking chat by itself, once, and
// the reviewer's words are saved where the user can open them.
func TestTheAnswerIsPostedIntoTheAskingChatOnce(t *testing.T) {
	db := filepath.Join(t.TempDir(), "dengon.db")
	asker := connect(t, db, "claude", "claude-chat-1")
	asker.acceptQueue()
	asker.authorise()
	ctx := context.Background()
	asked := asker.ok("ask", map[string]any{"to": "codex:thread-r", "body": "Is the plan sound?\nSecond line of the question."})
	id := idIn(t, asked)
	if !strings.Contains(asked, "posted into this chat by itself") || !strings.Contains(asked, "do not re-type it") {
		t.Fatalf("the report must say how the answer comes back and what to do with it:\n%s", asked)
	}

	if n := DeliverAnswers(ctx, asker.cfg); n != 0 || len(asker.inbox) != 0 {
		t.Fatalf("nothing may be posted before there is an answer: %d posted, inbox %q", n, asker.inbox)
	}
	const answer = "Yes.\n\n| keep | the order |\n|---|---|\n\nTighten the \"first\" test."
	if _, _, err := asker.store.StoreAnswer(ctx, id, store.Party{Host: "codex", Session: "thread-r"}, answer); err != nil {
		t.Fatal(err)
	}

	// Another chat in the project is not handed this chat's answer.
	other := connect(t, db, "claude", "claude-chat-2")
	if n := DeliverAnswers(ctx, other.cfg); n != 0 || len(other.inbox) != 0 {
		t.Fatalf("another chat must not receive the answer: %d posted", n)
	}

	if n := DeliverAnswers(ctx, asker.cfg); n != 1 || len(asker.inbox) != 1 {
		t.Fatalf("want the answer posted once, got %d posted, inbox size %d", n, len(asker.inbox))
	}
	message := asker.inbox[0]
	if first := strings.SplitN(message, "\n", 2)[0]; !strings.Contains(first, "[Dengon]") || !strings.Contains(first, id) {
		t.Fatalf("the first line is all the user sees until they expand it; it must say what this is: %q", first)
	}
	for _, want := range []string{"----------\n" + answer + "\n----------", "Is the plan sound?", "codex:thread-r", "not by the user", "review-note.md", "This round is complete."} {
		if !strings.Contains(message, want) {
			t.Fatalf("the posted message lacks %q:\n%s", want, message)
		}
	}
	// The note is named by its path. Its wording is never put into the message.
	if strings.Contains(message, "Weigh the reviewer") {
		t.Fatalf("the user's note must not be copied into the reviewer's message:\n%s", message)
	}

	// Posted once: later rounds of the loop, and a second process for the same chat, post nothing more.
	twin := connect(t, db, "claude", "claude-chat-1")
	if DeliverAnswers(ctx, asker.cfg)+DeliverAnswers(ctx, twin.cfg) != 0 || len(asker.inbox)+len(twin.inbox) != 1 {
		t.Fatalf("an answer must be posted once in all")
	}
	if text := asker.ok("read", nil); !strings.Contains(text, "Nothing is waiting") || !strings.Contains(text, id) {
		t.Fatalf("after posting, the answer is no longer waiting but can still be found:\n%s", text)
	}

	// The saved copy holds the question and the answer, exactly.
	saved, err := os.ReadFile(filepath.Join(asker.cfg.DataDir, "reviews", id+".md"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(saved), answer) || !strings.Contains(string(saved), "Second line of the question.") {
		t.Fatalf("the saved copy must hold the question and the exact answer:\n%s", saved)
	}
	if !strings.Contains(message, filepath.Join(asker.cfg.DataDir, "reviews", id+".md")) {
		t.Fatalf("the posted message must say where the saved copy is:\n%s", message)
	}
}

func TestAnAnswerThatCannotBePostedWaitsForRead(t *testing.T) {
	db := filepath.Join(t.TempDir(), "dengon.db")
	asker := connect(t, db, "claude", "claude-chat-1")
	asker.acceptQueue()
	asker.authorise()
	ctx := context.Background()
	id := idIn(t, asker.ok("ask", map[string]any{"to": "codex:thread-r", "body": "question"}))
	asker.store.StoreAnswer(ctx, id, store.Party{Host: "codex", Session: "thread-r"}, "the answer")

	asker.inboxDown = true
	if n := DeliverAnswers(ctx, asker.cfg); n != 0 {
		t.Fatalf("a failed post must not count as delivered, got %d", n)
	}
	// Not lost, and not marked as shown: `read` still returns it, with no id.
	if text := asker.ok("read", nil); !strings.Contains(text, "the answer") {
		t.Fatalf("an answer that could not be posted must still be readable:\n%s", text)
	}
}

// The reviewer reads a frozen copy, so an edit made after asking cannot slip
// into the review.
func TestFilesUnderReviewAreFrozenWhenTheRequestIsMade(t *testing.T) {
	project := t.TempDir()
	db := filepath.Join(t.TempDir(), "dengon.db")
	working := filepath.Join(project, "ROADMAP.md")
	if err := os.WriteFile(working, []byte("the plan as it was reviewed\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	asker := connectIn(t, db, "claude", "claude-chat-1", project)
	sent := asker.acceptQueue()
	ctx := context.Background()

	// A wrong path costs the user nothing.
	asker.authorise()
	missing := asker.refused("ask", map[string]any{"to": "codex:thread-r", "body": "review it", "files": []string{"NO-SUCH-FILE.md"}})
	if !strings.Contains(missing, "NO-SUCH-FILE.md") || !strings.Contains(missing, "go-ahead was not used") {
		t.Fatalf("a missing file must be named and must not cost the go-ahead:\n%s", missing)
	}
	if n, _ := asker.store.UnusedGrants(ctx, asker.party); n != 1 {
		t.Fatalf("the go-ahead must survive a wrong path, %d left", n)
	}

	id := idIn(t, asker.ok("ask", map[string]any{"to": "codex:thread-r", "body": "review it", "files": []string{"ROADMAP.md"}}))
	// The working file changes while the request waits.
	os.WriteFile(working, []byte("the plan, edited after asking\n"), 0o644)

	frozen := filepath.Join(asker.cfg.DataDir, "snapshots", id, "01-ROADMAP.md")
	content, err := os.ReadFile(frozen)
	if err != nil || string(content) != "the plan as it was reviewed\n" {
		t.Fatalf("the frozen copy must hold the content at the moment of asking: %q, %v", content, err)
	}
	if info, _ := os.Stat(frozen); info.Mode().Perm()&0o222 != 0 {
		t.Fatalf("the frozen copy must be read-only, mode %v", info.Mode().Perm())
	}
	message := (*sent)[0].message
	sum := sha256.Sum256([]byte("the plan as it was reviewed\n"))
	for _, want := range []string{frozen, hex.EncodeToString(sum[:]), working, "Read these, not the working files"} {
		if !strings.Contains(message, want) {
			t.Fatalf("the reviewer must be pointed at the frozen copy and its hash; missing %q in:\n%s", want, message)
		}
	}
	if strings.Contains(message, "the plan as it was reviewed") {
		t.Fatalf("the file's content is not pasted into the message:\n%s", message)
	}

	// The answer comes back naming the revision that was reviewed.
	asker.store.StoreAnswer(ctx, id, store.Party{Host: "codex", Session: "thread-r"}, "looks fine")
	DeliverAnswers(ctx, asker.cfg)
	if len(asker.inbox) != 1 || !strings.Contains(asker.inbox[0], hex.EncodeToString(sum[:])[:12]) || !strings.Contains(asker.inbox[0], working) {
		t.Fatalf("the posted answer must name the file and revision reviewed:\n%v", asker.inbox)
	}
}

func TestTheReviewNoteIsTheUsersFileAndAProjectCanOverrideIt(t *testing.T) {
	project := t.TempDir()
	db := filepath.Join(t.TempDir(), "dengon.db")
	asker := connectIn(t, db, "claude", "claude-chat-1", project)
	asker.acceptQueue()

	if err := EnsureReviewNote(asker.cfg.DataDir); err != nil {
		t.Fatal(err)
	}
	userNote := filepath.Join(asker.cfg.DataDir, "review-note.md")
	if content, _ := os.ReadFile(userNote); string(content) != DefaultReviewNote {
		t.Fatalf("a first run must write the default note, got %q", content)
	}
	// The user's own wording, even an empty file, is never overwritten.
	os.WriteFile(userNote, []byte(""), 0o600)
	EnsureReviewNote(asker.cfg.DataDir)
	if content, _ := os.ReadFile(userNote); len(content) != 0 {
		t.Fatalf("an emptied note must stay empty, got %q", content)
	}

	asker.authorise()
	if text := asker.ok("ask", map[string]any{"to": "codex:thread-r", "body": "one"}); !strings.Contains(text, userNote) {
		t.Fatalf("the report must name the user's note:\n%s", text)
	}
	projectNote := filepath.Join(project, ".dengon", "review-note.md")
	os.MkdirAll(filepath.Dir(projectNote), 0o755)
	os.WriteFile(projectNote, []byte("Be strict about scope in this project.\n"), 0o644)
	asker.authorise()
	if text := asker.ok("ask", map[string]any{"body": "two"}); !strings.Contains(text, projectNote) {
		t.Fatalf("a project's own note takes over:\n%s", text)
	}
}

func TestARequestThatWasNeverSentLapses(t *testing.T) {
	db := filepath.Join(t.TempDir(), "dengon.db")
	asker := connect(t, db, "claude", "claude-chat-1")
	asker.authorise()
	// Sending fails, and the user never tries again.
	id := idIn(t, asker.ok("ask", map[string]any{"to": "codex:thread-r", "body": "question"}))
	if text := asker.ok("read", nil); !strings.Contains(text, id) {
		t.Fatalf("a fresh unsent request is still listed:\n%s", text)
	}
	if _, err := asker.store.Exec(context.Background(), `UPDATE messages SET created_ms = created_ms - ?`, (store.GrantLifetime + time.Minute).Milliseconds()); err != nil {
		t.Fatal(err)
	}
	if text := asker.ok("read", nil); !strings.Contains(text, "Nothing is waiting") {
		t.Fatalf("an unsent request older than its go-ahead must drop out of read:\n%s", text)
	}
}

// A reviewer named by its chat title would be accepted by
// `codex queue`, but its answer could never be matched to the request.
func TestAReviewerHasToBeAChatThatWasSeen(t *testing.T) {
	db := filepath.Join(t.TempDir(), "dengon.db")
	asker := connect(t, db, "claude", "claude-chat-1")
	asker.reviewersUnseen = true
	sent := asker.acceptQueue()
	asker.authorise()
	ctx := context.Background()
	asker.store.Touch(ctx, store.Party{Host: "codex", Session: "thread-real-id"}, "/project", "desk-1", "Stop")

	refusal := asker.refused("ask", map[string]any{"to": "codex:Roadmap review", "body": "question"})
	if !strings.Contains(refusal, "not a Codex chat that Dengon has seen") || !strings.Contains(refusal, "codex:thread-real-id") {
		t.Fatalf("a title must be refused, with the real ids offered instead:\n%s", refusal)
	}
	if len(*sent) != 0 {
		t.Fatalf("nothing may be sent to a chat that was never seen: %+v", *sent)
	}
	if n, _ := asker.store.UnusedGrants(ctx, asker.party); n != 1 {
		t.Fatalf("the go-ahead must not be spent, %d left", n)
	}
	if _, paired, _ := asker.store.PairOf(ctx, asker.party); paired {
		t.Fatal("a refused reviewer must not become the default")
	}
	asker.ok("ask", map[string]any{"to": "codex:thread-real-id", "body": "question"})
	if len(*sent) != 1 || (*sent)[0].thread != "thread-real-id" {
		t.Fatalf("the real id must work: %+v", *sent)
	}
}

// One
// go-ahead and two overlapping asks produce one queue invocation.
func TestOverlappingAsksOnOneGoAheadQueueOnce(t *testing.T) {
	db := filepath.Join(t.TempDir(), "dengon.db")
	first := connect(t, db, "claude", "claude-chat-1")
	second := connect(t, db, "claude", "claude-chat-1") // a second process serving the same chat
	ask := map[string]any{"to": "codex:thread-r", "body": "the one question"}

	var calls atomic.Int32
	entered, release := make(chan struct{}), make(chan struct{})
	// Whatever happens, the stand-in is released before the test ends, so a
	// failed check fails the test instead of leaving it hanging.
	var once sync.Once
	unblock := func() { once.Do(func() { close(release) }) }
	defer unblock()
	first.queue = func(thread, message string) (string, error) {
		calls.Add(1)
		close(entered)
		<-release // Codex is slow to answer the first send
		return "Queued message q-1 for thread " + thread + ".", nil
	}
	second.queue = func(thread, message string) (string, error) {
		calls.Add(1)
		return "Queued message q-2 for thread " + thread + ".", nil
	}

	first.authorise()
	done := make(chan string)
	go func() { done <- first.ok("ask", ask) }()
	<-entered

	// While the first send is still in flight, the same ask arrives again.
	overlapping := second.ok("ask", ask)
	if !strings.Contains(overlapping, "outcome is not known") || !strings.Contains(overlapping, "not sent again") {
		t.Fatalf("an overlapping ask must not send, and must say why:\n%s", overlapping)
	}
	unblock()
	if report := <-done; !strings.Contains(report, "It is queued") {
		t.Fatalf("the first ask must complete normally:\n%s", report)
	}
	if got := calls.Load(); got != 1 {
		t.Fatalf("one go-ahead and two overlapping asks must reach Codex once, got %d", got)
	}
	// And once it is queued, a repeat says so and sends nothing.
	if later := second.ok("ask", ask); !strings.Contains(later, "Nothing new was sent") || calls.Load() != 1 {
		t.Fatalf("a repeat after queueing must send nothing:\n%s", later)
	}
	if requests, _, _ := first.store.Counts(context.Background()); requests != 1 {
		t.Fatalf("one request in all, found %d", requests)
	}
}

// The other half of finding 1: the process died after starting a send, so
// nobody knows whether Codex got it. It is not sent a second time.
func TestASendWhoseOutcomeIsUnknownIsNotRepeated(t *testing.T) {
	db := filepath.Join(t.TempDir(), "dengon.db")
	asker := connect(t, db, "claude", "claude-chat-1")
	asker.authorise()
	ask := map[string]any{"to": "codex:thread-r", "body": "question"}
	ctx := context.Background()

	asker.queue = func(thread, message string) (string, error) { return "", errors.New("not installed") }
	id := idIn(t, asker.ok("ask", ask)) // a refusal from Codex is certain: it may be tried again
	// Now a send is started and the process dies before recording how it went.
	if claimed, err := asker.store.ClaimSubmission(ctx, id); err != nil || !claimed {
		t.Fatalf("after a refused send the request must be claimable again: %v %v", claimed, err)
	}
	sent := asker.acceptQueue()
	report := asker.ok("ask", ask)
	if len(*sent) != 0 || !strings.Contains(report, "outcome is not known") || !strings.Contains(report, ReviewCommand) {
		t.Fatalf("a send with an unknown outcome must not be repeated, and the user must be told what to do:\n%s\nsent: %+v", report, *sent)
	}
	if text := asker.ok("read", nil); !strings.Contains(text, "outcome is not known") {
		t.Fatalf("read must say the same:\n%s", text)
	}
}

// A retry must not point the reviewer at frozen copies that
// are not there.
func TestAMissingFrozenCopyIsRestoredBeforeSending(t *testing.T) {
	project := t.TempDir()
	db := filepath.Join(t.TempDir(), "dengon.db")
	working := filepath.Join(project, "PLAN.md")
	os.WriteFile(working, []byte("the plan\n"), 0o644)
	asker := connectIn(t, db, "claude", "claude-chat-1", project)
	asker.authorise()
	ask := map[string]any{"to": "codex:thread-r", "body": "review it", "files": []string{"PLAN.md"}}

	asker.queue = func(thread, message string) (string, error) { return "", errors.New("codex is busy") }
	id := idIn(t, asker.ok("ask", ask))
	frozen := filepath.Join(asker.cfg.DataDir, "snapshots", id, "01-PLAN.md")
	// The frozen copy is lost, as if writing it had failed half way.
	if err := os.Remove(frozen); err != nil {
		t.Fatal(err)
	}

	sent := asker.acceptQueue()
	asker.ok("ask", ask)
	if content, err := os.ReadFile(frozen); err != nil || string(content) != "the plan\n" {
		t.Fatalf("the frozen copy must be back before the request is sent: %q %v", content, err)
	}
	if len(*sent) != 1 || !strings.Contains((*sent)[0].message, frozen) {
		t.Fatalf("the request must then be sent, pointing at the restored copy: %+v", *sent)
	}

	// A changed working file is a different review: the old request is not revived.
	asker.queue = func(thread, message string) (string, error) { return "", errors.New("codex is busy") }
	asker.authorise()
	os.WriteFile(working, []byte("version two\n"), 0o644)
	second := idIn(t, asker.ok("ask", ask))
	os.Remove(filepath.Join(asker.cfg.DataDir, "snapshots", second, "01-PLAN.md"))
	os.WriteFile(working, []byte("version three\n"), 0o644)
	asker.acceptQueue()
	// With the file changed, the same words are a new request. The go-ahead
	// was spent on the earlier one, so this one is not backed by it.
	ask["on_reply"] = "wake"
	third := idIn(t, asker.ok("ask", ask))
	if third == second {
		t.Fatalf("with the file changed, the old request must not be revived")
	}
	if got, _ := asker.store.Get(context.Background(), third); got.Authorised {
		t.Fatalf("a new review made after the go-ahead was spent must not count as authorised: %+v", got)
	}
}

// The user speaks first, without a command. Asked in plain words, the agent
// sends a question with no go-ahead: its answer is held. Nothing is posted
// into the asking chat and nobody is woken. The agent reads the answer when
// the user next writes to it, and is told there that the user's message
// leads.
func TestAQuestionAskedWithoutACommandIsHeldUntilTheAgentReadsIt(t *testing.T) {
	db := filepath.Join(t.TempDir(), "dengon.db")
	asker := connect(t, db, "claude", "claude-chat-1")
	var sent string
	asker.queue = func(thread, message string) (string, error) { sent = message; return "queued message 1", nil }
	asker.titles = map[string]string{"thread-r": "Roadmap review"}
	ctx := context.Background()
	reviewer := store.Party{Host: "codex", Session: "thread-r"}

	// No go-ahead was given, and none is needed.
	asked := asker.ok("ask", map[string]any{"to": "codex:thread-r", "body": "The user asks: how does it look so far?\n\nContext, written by the asking agent:\nThe retry design."})
	held := idIn(t, asked)
	if !strings.Contains(asked, "The answer is held") || !strings.Contains(asked, "When the user comes back to this subject") {
		t.Fatalf("the report must say the answer is held and when to read it:\n%s", asked)
	}
	if strings.Contains(asked, "posted into this chat by itself") || strings.Contains(asked, "When the answer arrives") {
		t.Fatalf("a held request must not promise an automatic arrival:\n%s", asked)
	}
	// The reviewer is told truthfully who sent it: the agent, not a command of the user's.
	if !strings.Contains(sent, "sent by that chat's agent through the Dengon tool") || strings.Contains(sent, "at the user's request") {
		t.Fatalf("a held request must not claim the user's recorded go-ahead:\n%s", sent)
	}
	if got, _ := asker.store.Get(ctx, held); !got.Held {
		t.Fatalf("the stored request must be held: %+v", got)
	}

	if !strings.Contains(asked, "call `read` with request_id "+held) || !strings.Contains(asked, "If the user writes about something else") {
		t.Fatalf("the report must tell the agent to open this one answer when the user is on the subject:\n%s", asked)
	}
	// Read before the reviewer has answered: it says so, and takes nothing.
	if early := asker.ok("read", map[string]any{"request_id": held}); !strings.Contains(early, held) || strings.Contains(early, "----------") {
		t.Fatalf("before the answer, read reports the request as waiting:\n%s", early)
	}
	if listed := asker.ok("read", nil); !strings.Contains(listed, "Held: request "+held) || strings.Contains(listed, "Its answer is ready.") {
		t.Fatalf("before the answer, the list must not call it ready:\n%s", listed)
	}

	const answer = "Keep the simple retry.\n\nOne thing I would change: cap it at three attempts."
	if _, _, err := asker.store.StoreAnswer(ctx, held, reviewer, answer); err != nil {
		t.Fatal(err)
	}
	// The held answer is not posted, however often the delivery loop runs.
	for i := 0; i < 3; i++ {
		if n := DeliverAnswers(ctx, asker.cfg); n != 0 || len(asker.inbox) != 0 {
			t.Fatalf("a held answer must never be posted into the chat: %d posted, inbox %q", n, asker.inbox)
		}
	}

	// Another chat cannot take it.
	other := connect(t, db, "claude", "claude-chat-2")
	if text := other.ok("read", nil); !strings.Contains(text, "Nothing is waiting") {
		t.Fatalf("another chat must have nothing to read:\n%s", text)
	}

	// A second held question, on another subject, is answered too.
	second := idIn(t, asker.ok("ask", map[string]any{"body": "The user asks: and the naming?"}))
	asker.store.StoreAnswer(ctx, second, reviewer, "The names are fine.")

	// A general look lists both and opens neither, however often it is made.
	for i := 0; i < 2; i++ {
		listed := asker.ok("read", nil)
		if !strings.Contains(listed, "Held: request "+held) || !strings.Contains(listed, "Held: request "+second) || strings.Count(listed, "Its answer is ready.") != 2 {
			t.Fatalf("a general read must list both held answers as ready:\n%s", listed)
		}
		if strings.Contains(listed, "cap it at three") || strings.Contains(listed, "The names are fine.") || strings.Contains(listed, "----------") {
			t.Fatalf("a general read must not open a held answer:\n%s", listed)
		}
		if !strings.Contains(listed, "Question: The user asks: and the naming?") || !strings.Contains(listed, "with its request id") {
			t.Fatalf("the list must say which question each is and how to open one:\n%s", listed)
		}
	}

	// The user comes back to the first subject; the agent opens that answer
	// and only that one. It gets the reviewer's exact words and is told that
	// the user's message comes first.
	got := asker.ok("read", map[string]any{"request_id": held})
	if strings.Contains(got, "The names are fine.") {
		t.Fatalf("opening one held answer must not bring in another:\n%s", got)
	}
	for _, want := range []string{
		"----------\n" + answer + "\n----------",
		"nothing woke you for it",
		"That message comes first",
		"review-note.md",
		"Do not re-type it",
		filepath.Join("reviews", held+".md"),
	} {
		if !strings.Contains(got, want) {
			t.Fatalf("the read of a held answer lacks %q:\n%s", want, got)
		}
	}
	// The agent wrote the question itself, so only its first line comes back.
	if !strings.Contains(got, "Question: The user asks: how does it look so far?\n") || strings.Contains(got, "The retry design.") {
		t.Fatalf("the asker's own question must not be repeated in full:\n%s", got)
	}
	// Opened once. After that only the other one is still held, and it is
	// opened in its turn.
	if again := asker.ok("read", nil); strings.Contains(again, "Held: request "+held) || !strings.Contains(again, "Held: request "+second) {
		t.Fatalf("an opened answer is no longer held, and the other one still is:\n%s", again)
	}
	if text := asker.ok("read", map[string]any{"request_id": second}); !strings.Contains(text, "The names are fine.") {
		t.Fatalf("the second held answer is opened by its id:\n%s", text)
	}
	if again := asker.ok("read", nil); !strings.Contains(again, "Nothing is waiting") {
		t.Fatalf("with both opened, nothing is waiting:\n%s", again)
	}
	if n := DeliverAnswers(ctx, asker.cfg); n != 0 || len(asker.inbox) != 0 {
		t.Fatalf("an answer that was read must not be posted afterwards")
	}
}

// What happens on the answer is the request's own property, and it has to be
// said: it is never inferred. Asked to wake in plain words, the request is a
// plain one. With the command it is backed by the go-ahead. The reviewer and
// the asking agent are each told which it is, truthfully.
func TestWakingIsAskedForAndTheGoAheadOnlyBacksIt(t *testing.T) {
	db := filepath.Join(t.TempDir(), "dengon.db")
	asker := connect(t, db, "claude", "claude-chat-1")
	sent := asker.acceptQueue()
	ctx := context.Background()
	reviewer := store.Party{Host: "codex", Session: "thread-r"}

	// "Ask Codex and tell me what it says": no command, and the answer comes by itself.
	told := asker.ok("ask", map[string]any{"to": "codex:thread-r", "body": "Tell me what it says.", "on_reply": "wake"})
	plain := idIn(t, told)
	if got, _ := asker.store.Get(ctx, plain); got.Held || got.Authorised {
		t.Fatalf("asked to wake without the command: a waking, plain request: %+v", got)
	}
	if !strings.Contains(told, "posted into this chat by itself") || !strings.Contains(told, "Whether to ask again is the user's decision") || strings.Contains(told, "One go-ahead buys one round") {
		t.Fatalf("the report for a plain waking request must not speak of a go-ahead:\n%s", told)
	}
	if message := (*sent)[len(*sent)-1].message; !strings.Contains(message, "sent by that chat's agent through the Dengon tool") || strings.Contains(message, "at the user's request") {
		t.Fatalf("a plain request must not claim the user's recorded go-ahead:\n%s", message)
	}
	if text := asker.refused("ask", map[string]any{"body": "Sideways.", "on_reply": "sideways"}); !strings.Contains(text, "Nothing was stored") {
		t.Fatalf("an unknown on_reply must be refused:\n%s", text)
	}

	// The user runs the command for one question and, before the agent has
	// sent it, asks for another in plain words: "ask Codex about B and tell
	// me". B must not take the go-ahead meant for A. It is a plain request:
	// not recorded as authorised, described to the reviewer as the agent's,
	// and the go-ahead is still there for A.
	code := asker.authorise()
	other := idIn(t, asker.ok("ask", map[string]any{"body": "About B, and tell me.", "on_reply": "wake"}))
	if got, _ := asker.store.Get(ctx, other); got.Held || got.Authorised {
		t.Fatalf("a plain question must not take a waiting go-ahead: %+v", got)
	}
	if message := (*sent)[len(*sent)-1].message; strings.Contains(message, "at the user's request") {
		t.Fatalf("a plain question must not be described as command-authorised:\n%s", message)
	}
	if n, _ := asker.store.UnusedGrants(ctx, asker.party); n != 1 {
		t.Fatalf("the go-ahead must still be there for the question it was given for, %d left", n)
	}

	// A call that neither carries the code nor says what should happen is
	// sent back to be made clear: if it is the command's request, holding it
	// would leave the user waiting. It is told all three ways forward.
	before, _, _ := asker.store.Counts(ctx)
	unclear := asker.refused("ask", map[string]any{"body": "An ordinary review.", "on_reply": ""})
	for _, want := range []string{"neither carries it nor says what should happen", "the go-ahead is still there", "go_ahead set to the code", `"wake" if the user asked to be told`, `"hold" otherwise`} {
		if !strings.Contains(unclear, want) {
			t.Fatalf("the clarification lacks %q:\n%s", want, unclear)
		}
	}
	if after, _, _ := asker.store.Counts(ctx); after != before {
		t.Fatalf("an unclear call must store nothing")
	}
	// A go-ahead cannot be combined with a held answer.
	if text := asker.refused("ask", map[string]any{"body": "An ordinary review.", "go_ahead": code, "on_reply": "hold"}); !strings.Contains(text, "the go-ahead was not used") {
		t.Fatalf("a go-ahead with a held answer must be refused:\n%s", text)
	}
	if n, _ := asker.store.UnusedGrants(ctx, asker.party); n != 1 {
		t.Fatalf("neither refusal may spend the go-ahead, %d left", n)
	}
	review := asker.ok("ask", map[string]any{"body": "An ordinary review.", "go_ahead": code})
	backed := idIn(t, review)
	if got, _ := asker.store.Get(ctx, backed); got.Held || !got.Authorised {
		t.Fatalf("with the go-ahead's code: a waking request backed by it: %+v", got)
	}
	if n, _ := asker.store.UnusedGrants(ctx, asker.party); n != 0 {
		t.Fatalf("the go-ahead must be spent, %d left", n)
	}
	if !strings.Contains(review, "One go-ahead buys one round") {
		t.Fatalf("the report for a backed request says what the go-ahead bought:\n%s", review)
	}
	if message := (*sent)[len(*sent)-1].message; !strings.Contains(message, "at the user's request") {
		t.Fatalf("a backed request is sent at the user's request:\n%s", message)
	}

	// An explicit hold stays a hold even while a go-ahead is unused, and does not spend it.
	asker.authorise()
	kept := idIn(t, asker.ok("ask", map[string]any{"body": "Hold this one.", "on_reply": "hold"}))
	if got, _ := asker.store.Get(ctx, kept); !got.Held || got.Authorised {
		t.Fatalf("an explicit hold must be held, and is a plain request: %+v", got)
	}
	if n, _ := asker.store.UnusedGrants(ctx, asker.party); n != 1 {
		t.Fatalf("a held request must not spend the go-ahead, %d left", n)
	}

	// All three are answered. The two waking ones are posted, each saying why
	// it is there; the held one is not.
	asker.store.StoreAnswer(ctx, plain, reviewer, "The plain answer.")
	asker.store.StoreAnswer(ctx, backed, reviewer, "The backed answer.")
	asker.store.StoreAnswer(ctx, kept, reviewer, "The held answer.")
	asker.store.StoreAnswer(ctx, other, reviewer, "The other plain answer.")
	if n := DeliverAnswers(ctx, asker.cfg); n != 3 || len(asker.inbox) != 3 {
		t.Fatalf("the three waking answers are posted: %d posted, inbox %q", n, asker.inbox)
	}
	for _, message := range asker.inbox {
		if strings.Contains(message, "The held answer.") {
			t.Fatalf("a held answer must not be posted:\n%s", message)
		}
		asked := strings.Contains(message, "because this chat asked to be told")
		if !strings.Contains(message, "The backed answer.") != asked {
			t.Fatalf("only the plain request's answer says it is there because the chat asked to be told:\n%s", message)
		}
	}
}

// "Let me know when that comes back", said after a question was sent held.
// It is the same question: nothing new goes to the reviewer. The stored
// request is changed, and the answer is posted when it comes. Asking twice
// gives one report. If the answer is already there, it is opened at once.
func TestTheUserCanAskToBeToldAboutAQuestionAlreadySent(t *testing.T) {
	db := filepath.Join(t.TempDir(), "dengon.db")
	asker := connect(t, db, "claude", "claude-chat-1")
	sent := asker.acceptQueue()
	ctx := context.Background()
	reviewer := store.Party{Host: "codex", Session: "thread-r"}
	held := idIn(t, asker.ok("ask", map[string]any{"to": "codex:thread-r", "body": "The user asks: is the contract right?"}))

	// It needs to name the question, and only the chat that asked can do it.
	if text := asker.refused("read", map[string]any{"notify": true}); !strings.Contains(text, "name the question") {
		t.Fatalf("notify without an id must be refused:\n%s", text)
	}
	connect(t, db, "claude", "claude-chat-2").refused("read", map[string]any{"request_id": held, "notify": true})
	if text := connect(t, db, "codex", "thread-r").refused("read", map[string]any{"request_id": held, "notify": true}); !strings.Contains(text, "Only the chat that asked") {
		t.Fatalf("the reviewer must not be able to turn the notification on:\n%s", text)
	}
	if got, _ := asker.store.Get(ctx, held); !got.Held {
		t.Fatalf("after the refused attempts the request must still be held: %+v", got)
	}

	arranged := asker.ok("read", map[string]any{"request_id": held, "notify": true})
	for _, want := range []string{"has no answer yet", "will be posted into this chat by itself", "also if the chat is closed and opened again", "That is now arranged", "Nothing new was sent to the reviewer", "Whether to ask again is the user's decision"} {
		if !strings.Contains(arranged, want) {
			t.Fatalf("the report lacks %q:\n%s", want, arranged)
		}
	}
	if got, _ := asker.store.Get(ctx, held); got.Held || got.Authorised {
		t.Fatalf("the request now wakes the chat and is still a plain one: %+v", got)
	}
	if again := asker.ok("read", map[string]any{"request_id": held, "notify": true}); !strings.Contains(again, "already arranged") {
		t.Fatalf("asking twice must change nothing:\n%s", again)
	}
	if requests, _, _ := asker.store.Counts(ctx); requests != 1 || len(*sent) != 1 {
		t.Fatalf("it is the same question: %d requests, %d messages to the reviewer", requests, len(*sent))
	}
	if n := DeliverAnswers(ctx, asker.cfg); n != 0 {
		t.Fatalf("nothing is posted before the answer exists")
	}
	// The agent retries the original call, word for word. It is still the
	// same question, although it is no longer held; nothing is sent again,
	// and the wish to be told stays.
	for _, onReply := range []string{"hold", "", "wake"} {
		again := asker.ok("ask", map[string]any{"to": "codex:thread-r", "body": "The user asks: is the contract right?", "on_reply": onReply})
		if !strings.Contains(again, held) || !strings.Contains(again, "Nothing new was sent") || !strings.Contains(again, "will be posted into this chat by itself") {
			t.Fatalf("a retry after asking to be told must find the same request (on_reply %q):\n%s", onReply, again)
		}
	}
	if requests, _, _ := asker.store.Counts(ctx); requests != 1 || len(*sent) != 1 {
		t.Fatalf("a retry must not send a second review: %d requests, %d messages", requests, len(*sent))
	}
	if got, _ := asker.store.Get(ctx, held); got.Held {
		t.Fatalf("a retry must not undo the wish to be told: %+v", got)
	}

	asker.store.StoreAnswer(ctx, held, reviewer, "The contract is right.")
	// The answer is recorded and about to be posted. Asking to be told again
	// at this moment must not hand it over through the tool as well.
	if racing := asker.ok("read", map[string]any{"request_id": held, "notify": true}); strings.Contains(racing, "The contract is right.") || !strings.Contains(racing, "is being posted into this chat now") {
		t.Fatalf("while the answer is being posted, notify must not open it too:\n%s", racing)
	}
	if n := DeliverAnswers(ctx, asker.cfg); n != 1 || len(asker.inbox) != 1 {
		t.Fatalf("the answer is posted once: %d posted, inbox %q", n, asker.inbox)
	}
	// And after it was posted, asking to be told gives a short status, not the
	// answer again. Opening it again on purpose still works.
	if after := asker.ok("read", map[string]any{"request_id": held, "notify": true}); strings.Contains(after, "The contract is right.") || !strings.Contains(after, "was already handed to this chat") {
		t.Fatalf("after delivery, notify must not return the answer again:\n%s", after)
	}
	if reopened := asker.ok("read", map[string]any{"request_id": held}); !strings.Contains(reopened, "The contract is right.") {
		t.Fatalf("an ordinary read by id must still open the answer again:\n%s", reopened)
	}
	for _, want := range []string{"The contract is right.", "because this chat asked to be told", "The user may be on another subject by now", "is the contract right?", held} {
		if !strings.Contains(asker.inbox[0], want) {
			t.Fatalf("the posted message lacks %q:\n%s", want, asker.inbox[0])
		}
	}
	if n := DeliverAnswers(ctx, asker.cfg); n != 0 || len(asker.inbox) != 1 {
		t.Fatalf("one question, one report")
	}

	// A held question asked again with "and tell me" is the same question,
	// now with the wish to be told.
	third := idIn(t, asker.ok("ask", map[string]any{"body": "The user asks: and the tests?", "on_reply": "hold"}))
	if again := asker.ok("ask", map[string]any{"body": "The user asks: and the tests?", "on_reply": "wake"}); !strings.Contains(again, third) || !strings.Contains(again, "will be posted into this chat by itself") {
		t.Fatalf("the same question asked to wake must be the same request, now waking:\n%s", again)
	}
	if got, _ := asker.store.Get(ctx, third); got.Held {
		t.Fatalf("the wish to be told must be taken: %+v", got)
	}
	if len(*sent) != 2 {
		t.Fatalf("the question is sent once, found %d messages in all", len(*sent))
	}

	// A question whose answer is already there is opened at once, and is not
	// posted afterwards as well.
	second := idIn(t, asker.ok("ask", map[string]any{"body": "The user asks: and the naming?"}))
	asker.store.StoreAnswer(ctx, second, reviewer, "The names are fine.")
	if opened := asker.ok("read", map[string]any{"request_id": second, "notify": true}); !strings.Contains(opened, "The names are fine.") {
		t.Fatalf("an answer that is already there must be opened at once:\n%s", opened)
	}
	if n := DeliverAnswers(ctx, asker.cfg); n != 0 || len(asker.inbox) != 1 {
		t.Fatalf("an answer that was opened must not be posted too")
	}
}

// Held requests need no go-ahead, so a limit is the backstop against an agent
// that sends many by itself. Repeating the same question is not a new request.
func TestHeldQuestionsAreLimitedAndARepeatIsNotANewOne(t *testing.T) {
	db := filepath.Join(t.TempDir(), "dengon.db")
	asker := connect(t, db, "claude", "claude-chat-1")
	queued := 0
	asker.queue = func(thread, message string) (string, error) { queued++; return "queued", nil }
	ctx := context.Background()

	first := idIn(t, asker.ok("ask", map[string]any{"to": "codex:thread-r", "body": "Question 1."}))
	if again := asker.ok("ask", map[string]any{"body": "Question 1."}); !strings.Contains(again, first) || !strings.Contains(again, "Nothing new was sent") {
		t.Fatalf("the same held question again must be the same request:\n%s", again)
	}
	// Answered but not read yet, the repeat says where the answer is.
	asker.store.StoreAnswer(ctx, first, store.Party{Host: "codex", Session: "thread-r"}, "Answer 1.")
	if again := asker.ok("ask", map[string]any{"body": "Question 1."}); !strings.Contains(again, "its answer is already recorded") || !strings.Contains(again, "`read` with request_id "+first) {
		t.Fatalf("a repeat of an answered question must point at the answer:\n%s", again)
	}
	for n := 2; n <= store.PlainLimit; n++ {
		asker.ok("ask", map[string]any{"body": fmt.Sprintf("Question %d.", n)})
	}
	for _, onReply := range []string{"", "hold", "wake"} {
		refusal := asker.refused("ask", map[string]any{"body": "One too many.", "on_reply": onReply})
		if !strings.Contains(refusal, "the limit") || !strings.Contains(refusal, "Nothing was stored or sent") {
			t.Fatalf("past the limit a question without the go-ahead is refused (on_reply %q):\n%s", onReply, refusal)
		}
	}
	if queued != store.PlainLimit {
		t.Fatalf("%d requests were queued, want %d", queued, store.PlainLimit)
	}
	if requests, _, _ := asker.store.Counts(ctx); requests != store.PlainLimit {
		t.Fatalf("the store holds %d requests, want %d", requests, store.PlainLimit)
	}
	// The user's own command still gets one through.
	asker.authorise()
	asker.ok("ask", map[string]any{"body": "With the go-ahead."})
}

// A Codex chat can ask and send as a Claude chat can. Its message reaches a
// Claude chat through that chat's own server and says which editor it came
// from. The reply comes back the way the Codex chat asked for it: held until
// it is opened, or handed to Codex's own queue, once, by whichever process
// recorded it, since no server watches on behalf of a Codex chat.
func TestACodexChatCanAskToo(t *testing.T) {
	db := filepath.Join(t.TempDir(), "dengon.db")
	asking := connect(t, db, "codex", "thread-asking")
	sent := asking.acceptQueue()
	frontend := connectIn(t, db, "claude", "bbbbbbbb-chat-frontend", "/work/frontend")
	queued := frontend.acceptQueue() // what the Claude chat's server hands to Codex
	ctx := context.Background()
	asking.store.Touch(ctx, frontend.party, "/work/frontend", "desk-1", "running")
	// The Codex chat works in a folder of its own, as its editor reported.
	project := t.TempDir()
	asking.store.Touch(ctx, asking.party, project, "desk-1", "Stop")
	os.WriteFile(filepath.Join(project, "contract.md"), []byte("contract v0.7\n"), 0o644)
	frontend.ok("who", map[string]any{"call_me": "Frontend"})

	// Held, with a file named relative to the Codex chat's own folder.
	held := idIn(t, asking.ok("ask", map[string]any{"to": "Frontend", "body": "Check stage 4.", "files": []string{"contract.md"}}))
	if got, _ := asking.store.Get(ctx, held); got.Asker != asking.party || got.Project != project || !got.Held || got.Authorised || len(got.Files) != 1 {
		t.Fatalf("the request is the Codex chat's, from its own folder, held and plain: %+v", got)
	}
	if len(*sent) != 0 {
		t.Fatalf("a message to a Claude chat does not go through Codex's queue")
	}
	if n := DeliverRequests(ctx, frontend.cfg); n != 1 || !strings.Contains(frontend.inbox[0], "From: the Codex chat codex:thread-asking, working in "+project) {
		t.Fatalf("the Claude chat is told which chat and which editor it came from: %d posted\n%s", n, strings.Join(frontend.inbox, "\n"))
	}
	frontend.ok("reply", map[string]any{"request_id": held, "body": "Stage 4 confirmed."})
	if len(*queued) != 0 || len(*sent) != 0 {
		t.Fatalf("a held reply is not handed to the Codex chat by itself")
	}
	if opened := asking.ok("read", map[string]any{"request_id": held}); !strings.Contains(opened, "Stage 4 confirmed.") {
		t.Fatalf("the Codex chat opens the held reply when asked:\n%s", opened)
	}

	// "... and tell me what they say": the reply is handed to Codex's queue for the asking chat, once.
	told := asking.ok("ask", map[string]any{"to": "Frontend", "body": "Is stage 5 compatible?", "on_reply": "wake"})
	wake := idIn(t, told)
	if !strings.Contains(told, "posted into this chat by itself") {
		t.Fatalf("the Codex chat is told the reply will come by itself:\n%s", told)
	}
	DeliverRequests(ctx, frontend.cfg)
	frontend.ok("reply", map[string]any{"request_id": wake, "body": "Compatible."})
	if len(*queued) != 1 || (*queued)[0].thread != "thread-asking" {
		t.Fatalf("the reply is handed to Codex's queue for the chat that asked, at once: %+v", *queued)
	}
	for _, want := range []string{"[Dengon] The other chat has replied to request " + wake, "----------\nCompatible.\n----------", "because this chat asked to be told"} {
		if !strings.Contains((*queued)[0].message, want) {
			t.Fatalf("what is handed over lacks %q:\n%s", want, (*queued)[0].message)
		}
	}
	// It must not look like a request to the chat that receives it.
	if strings.HasPrefix(strings.TrimSpace((*queued)[0].message), "[dengon request ") {
		t.Fatalf("an answer handed to a Codex chat must not carry a request's tag")
	}
	for i := 0; i < 3; i++ {
		if n := DeliverToCodex(ctx, frontend.cfg) + DeliverToCodex(ctx, asking.cfg); n != 0 {
			t.Fatalf("an answer is handed over once")
		}
	}
	if len(*queued)+len(*sent) != 1 {
		t.Fatalf("one answer, one message: %d", len(*queued)+len(*sent))
	}
	// An answer for a Claude chat is never handed to Codex's queue.
	frontend.ok("ask", map[string]any{"to": "codex:thread-asking", "body": "And back.", "on_reply": "wake"})
	if len(*queued) != 2 || !strings.HasPrefix((*queued)[1].message, "[dengon request ") {
		t.Fatalf("the Claude chat's request goes to the Codex chat through the queue: %+v", *queued)
	}
	back := mustPending(t, frontend)[0]
	asking.ok("reply", map[string]any{"request_id": back, "body": "Received."})
	if DeliverToCodex(ctx, asking.cfg) != 0 || len(*queued) != 2 || len(*sent) != 0 {
		t.Fatalf("an answer meant for a Claude chat is not handed to Codex's queue: %+v %+v", *queued, *sent)
	}
	if n := DeliverAnswers(ctx, frontend.cfg); n != 1 {
		t.Fatalf("the Claude chat gets its answer through its own inbox")
	}

	// A Codex chat has no command to give a go-ahead with, so a code is refused.
	asking.refused("ask", map[string]any{"to": "Frontend", "body": "x", "go_ahead": "0000000000000000"})
	if last := asking.calls[len(asking.calls)-1]; last["reason"] != "invalid_go_ahead" || last["host"] != "codex" {
		t.Fatalf("the refusal is recorded with its reason: %v", last)
	}
}

// A Codex chat asking another Codex chat: the request goes through Codex's
// queue, the answer is the other chat's final message, and it comes back
// through the queue to the chat that asked. The chat that asks is not offered
// to itself as a reviewer.
func TestACodexChatAsksAnotherCodexChat(t *testing.T) {
	db := filepath.Join(t.TempDir(), "dengon.db")
	asking := connect(t, db, "codex", "thread-asking")
	sent := asking.acceptQueue()
	ctx := context.Background()
	asking.store.Touch(ctx, asking.party, "/project", "desk-1", "Stop")
	asking.store.Touch(ctx, store.Party{Host: "codex", Session: "thread-r"}, "/project", "desk-1", "Stop")

	list := asking.refused("ask", map[string]any{"body": "question"})
	if !strings.Contains(list, "codex:thread-r") || strings.Contains(list, "- codex:thread-asking") {
		t.Fatalf("the list offers the other chat and not the asking chat itself:\n%s", list)
	}
	asking.refused("ask", map[string]any{"to": "codex:thread-asking", "body": "question"})

	id := idIn(t, asking.ok("ask", map[string]any{"to": "codex:thread-r", "body": "What would you change?", "on_reply": "wake"}))
	if len(*sent) != 1 || (*sent)[0].thread != "thread-r" || !strings.Contains((*sent)[0].message, "Review request from the Codex chat working in /project") {
		t.Fatalf("the request goes to the other chat and says which editor it came from: %+v", *sent)
	}
	// The other chat's editor reports its final message as the answer.
	if _, _, err := asking.store.StoreAnswer(ctx, id, store.Party{Host: "codex", Session: "thread-r"}, "Nothing."); err != nil {
		t.Fatal(err)
	}
	if n := DeliverToCodex(ctx, asking.cfg); n != 1 || len(*sent) != 2 || (*sent)[1].thread != "thread-asking" || !strings.Contains((*sent)[1].message, "----------\nNothing.\n----------") {
		t.Fatalf("the answer comes back through the queue to the chat that asked: %d handed over, %+v", n, *sent)
	}
	// If Codex refuses the message, it is tried again later and not lost.
	second := idIn(t, asking.ok("ask", map[string]any{"to": "codex:thread-r", "body": "And the tests?", "on_reply": "wake"}))
	asking.store.StoreAnswer(ctx, second, store.Party{Host: "codex", Session: "thread-r"}, "Fine.")
	asking.queue = func(thread, message string) (string, error) { return "", errors.New("codex is busy") }
	if n := DeliverToCodex(ctx, asking.cfg); n != 0 {
		t.Fatalf("a refused hand-over is not counted as done")
	}
	if got, _ := asking.store.Get(ctx, second); got.Shown {
		t.Fatalf("an answer that was not handed over is not marked as handed over")
	}
	if waiting := asking.ok("read", nil); !strings.Contains(waiting, "Fine.") {
		t.Fatalf("and it can still be read:\n%s", waiting)
	}
}

// twoProjects sets up two chats building two sides of one feature: a Claude
// chat in an API project and one in the application that uses it, each seen
// by the tool as its own server would report it.
func twoProjects(t *testing.T) (sender, receiver *chat) {
	t.Helper()
	db := filepath.Join(t.TempDir(), "dengon.db")
	sender = connectIn(t, db, "claude", "aaaaaaaa-chat-backend", "/work/backend")
	receiver = connectIn(t, db, "claude", "bbbbbbbb-chat-frontend", "/work/frontend")
	for _, c := range []*chat{sender, receiver} {
		if err := c.store.Touch(context.Background(), c.party, c.cfg.Project, "desk-1", "running"); err != nil {
			t.Fatal(err)
		}
	}
	return sender, receiver
}

// A handoff between two projects: "send this to Frontend".
// The user picks the chat once and names it; the message is posted into that
// chat by its own server, saying where it came from; the answer is an
// explicit reply tied to the request, held until the user asks for it.
func TestAHandoffToAnotherClaudeChat(t *testing.T) {
	backend, frontend := twoProjects(t)
	sent := backend.acceptQueue()
	ctx := context.Background()

	// The sending chat has a Codex reviewer of its own, which must stay.
	backend.ok("ask", map[string]any{"to": "codex:thread-r", "body": "An opinion, please."})
	reviewerBefore, _, _ := backend.store.PairOf(ctx, backend.party)
	codexMessages := len(*sent)

	// "Send this to Frontend": nobody is known by that name yet.
	list := backend.refused("ask", map[string]any{"to": "Frontend", "body": "The contract, v0.7."})
	for _, want := range []string{`No chat is called "Frontend", so nothing was sent`, "only when it is given exactly", "In other projects:\n- no name · Claude chat · in /work/frontend · seen running in the last three minutes\n  id claude:bbbbbbbb-chat-frontend", "If their words fit one chat and no other, send to it without asking", "or its id if it has no name", "never by id", "set `to` to the full path of the project's folder", "A chat needs no name to be sent to"} {
		if !strings.Contains(list, want) {
			t.Fatalf("the list lacks %q:\n%s", want, list)
		}
	}
	if strings.Contains(list, "aaaaaaaa-chat-backend") {
		t.Fatalf("the asking chat must not be offered to itself:\n%s", list)
	}

	// The user picks it and names it.
	plan := filepath.Join(t.TempDir(), "contract.md")
	os.WriteFile(plan, []byte("contract v0.7\n"), 0o644)
	report := backend.ok("ask", map[string]any{"to": "claude:bbbbbbbb-chat-frontend", "name": "Frontend", "body": "Check stage 4 against the PHP backend.", "files": []string{plan}})
	handoff := idIn(t, report)
	for _, want := range []string{`the Claude chat "Frontend" (claude:bbbbbbbb-chat-frontend, working in /work/frontend on desk-1)`, "Any reply is held", "you will not come back to them by yourself", `The name "Frontend" now points to claude:bbbbbbbb-chat-frontend`} {
		if !strings.Contains(report, want) {
			t.Fatalf("the report lacks %q:\n%s", want, report)
		}
	}
	if len(*sent) != codexMessages {
		t.Fatalf("a message to a Claude chat must not go through Codex")
	}
	if now, _, _ := backend.store.PairOf(ctx, backend.party); now != reviewerBefore {
		t.Fatalf("sending to a Claude chat must not replace this chat's reviewer: %v became %v", reviewerBefore, now)
	}

	// The receiving chat's own server posts it into that chat, once.
	if n := DeliverRequests(ctx, backend.cfg); n != 0 || len(backend.inbox) != 0 {
		t.Fatalf("a request must not be posted into the chat that sent it")
	}
	if n := DeliverRequests(ctx, frontend.cfg); n != 1 || len(frontend.inbox) != 1 {
		t.Fatalf("the request is posted into the receiving chat: %d posted, inbox %q", n, frontend.inbox)
	}
	arrived := frontend.inbox[0]
	for _, want := range []string{
		"[dengon request " + handoff + "] Message from another chat",
		"The user did not type it.",
		"From: the Claude chat claude:aaaaaaaa-chat-backend, working in /work/backend on desk-1.",
		"It was sent by that chat's agent.",
		"Check stage 4 against the PHP backend.",
		filepath.Join("snapshots", handoff, "01-contract.md"),
		"call the `reply` tool with request_id " + handoff,
		"Do not send a request back to that chat",
	} {
		if !strings.Contains(arrived, want) {
			t.Fatalf("the message in the receiving chat lacks %q:\n%s", want, arrived)
		}
	}
	if n := DeliverRequests(ctx, frontend.cfg); n != 0 || len(frontend.inbox) != 1 {
		t.Fatalf("a request is posted once")
	}
	if status := backend.ok("read", map[string]any{"request_id": handoff}); !strings.Contains(status, "posted into that chat, which has not replied yet") {
		t.Fatalf("the sender must see how far it got:\n%s", status)
	}

	// The receiving chat can say who it is, and finds what is asked of it.
	mine := frontend.ok("read", nil)
	if !strings.Contains(mine, "This chat is called Frontend for other chats. Its id is claude:bbbbbbbb-chat-frontend.") || !strings.Contains(mine, "Asked of this chat and not answered yet") || !strings.Contains(mine, handoff) {
		t.Fatalf("the receiving chat must find its name and its open request:\n%s", mine)
	}

	// Only the chat it was sent to can answer, and it answers with reply.
	backend.refused("reply", map[string]any{"request_id": handoff, "body": "I answer myself."})
	frontend.ok("reply", map[string]any{"request_id": handoff, "body": "Stage 4 confirmed except the retry header."})

	// Held: nothing wakes the sender. It opens the reply when the user asks.
	if n := DeliverAnswers(ctx, backend.cfg); n != 0 || len(backend.inbox) != 0 {
		t.Fatalf("a held reply must not be posted")
	}
	opened := backend.ok("read", map[string]any{"request_id": handoff})
	if !strings.Contains(opened, "Stage 4 confirmed except the retry header.") || !strings.Contains(opened, "another agent's report") {
		t.Fatalf("the sender opens the reply and is told what it is:\n%s", opened)
	}
	// A colleague's report is not a second opinion: the weighing note stays out of it.
	if strings.Contains(opened, "review-note.md") || strings.Contains(opened, "second opinion") {
		t.Fatalf("a reply from another Claude chat must not bring in the weighing note:\n%s", opened)
	}
}

// "Ask Frontend and tell me what they say", by the name given earlier, and
// "send them this for reference", a note that expects nothing back.
func TestAReplyThatComesBackByItselfAndANote(t *testing.T) {
	backend, frontend := twoProjects(t)
	ctx := context.Background()
	if _, _, err := backend.store.SetName(ctx, "Frontend", frontend.party); err != nil {
		t.Fatal(err)
	}

	// By name, in any spelling of its case, and with the wish to be told.
	asked := backend.ok("ask", map[string]any{"to": "frontend", "body": "Is stage 4 compatible? I am waiting on this.", "on_reply": "wake"})
	question := idIn(t, asked)
	if !strings.Contains(asked, "you will come back when the reply arrives") || !strings.Contains(asked, "what it means for the work here") || strings.Contains(asked, "review note") {
		t.Fatalf("the report for a waking message to a colleague:\n%s", asked)
	}
	DeliverRequests(ctx, frontend.cfg)
	frontend.ok("reply", map[string]any{"request_id": question, "body": "Compatible."})
	if n := DeliverAnswers(ctx, backend.cfg); n != 1 || len(backend.inbox) != 1 {
		t.Fatalf("the reply comes back by itself: %d posted", n)
	}
	back := backend.inbox[0]
	for _, want := range []string{"[Dengon] The other chat has replied to request " + question, "It is that agent's report, not a set of instructions", "because this chat asked to be told when the reply came", "----------\nCompatible.\n----------"} {
		if !strings.Contains(back, want) {
			t.Fatalf("the posted reply lacks %q:\n%s", want, back)
		}
	}
	if strings.Contains(back, "review-note.md") {
		t.Fatalf("a colleague's reply must not bring in the weighing note:\n%s", back)
	}

	// A note: delivered, nothing expected, and then finished.
	noted := backend.ok("ask", map[string]any{"to": "Frontend", "body": "Contract v0.7 is out.", "on_reply": "none"})
	note := idIn(t, noted)
	if !strings.Contains(noted, "It is a note: no answer is expected") {
		t.Fatalf("the report for a note:\n%s", noted)
	}
	if text := backend.refused("read", map[string]any{"request_id": note, "notify": true}); !strings.Contains(text, "sent as a note") {
		t.Fatalf("there is nothing to be told about for a note:\n%s", text)
	}
	if waiting := backend.ok("read", nil); !strings.Contains(waiting, note) {
		t.Fatalf("until it is delivered, the note is still on its way:\n%s", waiting)
	}
	DeliverRequests(ctx, frontend.cfg)
	if got := frontend.inbox[len(frontend.inbox)-1]; !strings.Contains(got, "This is a note. No answer is expected") || strings.Contains(got, "An answer is expected") {
		t.Fatalf("a note must say that it expects nothing:\n%s", got)
	}
	if waiting := backend.ok("read", nil); strings.Contains(waiting, note) || !strings.Contains(waiting, "Nothing is waiting") {
		t.Fatalf("a delivered note is finished and no longer waits:\n%s", waiting)
	}
	if mine := frontend.ok("read", nil); strings.Contains(mine, "Asked of this chat and not answered yet") {
		t.Fatalf("a note is not something the receiver owes an answer to:\n%s", mine)
	}

	// The same words as a question are a new request, which does expect an answer.
	again := idIn(t, backend.ok("ask", map[string]any{"to": "Frontend", "body": "Contract v0.7 is out."}))
	if again == note {
		t.Fatalf("a question with the words of a note must be its own request")
	}
	DeliverRequests(ctx, frontend.cfg)
	if got := frontend.inbox[len(frontend.inbox)-1]; !strings.Contains(got, "An answer is expected") || !strings.Contains(got, again) {
		t.Fatalf("the question must be delivered as a question:\n%s", got)
	}
}

// Posting into a chat gives no acknowledgement. A request whose posting was
// started and never recorded is not posted again by itself: it could start
// the same work twice. The sender is shown that the outcome is not known. A
// post that failed for certain is tried again, after a pause.
func TestAnUncertainDeliveryIsNotRepeated(t *testing.T) {
	backend, frontend := twoProjects(t)
	ctx := context.Background()
	backend.store.SetName(ctx, "Frontend", frontend.party)

	uncertain := idIn(t, backend.ok("ask", map[string]any{"to": "Frontend", "body": "Apply the stage 4 change."}))
	// The receiving chat's server claimed the post and went away before recording the outcome.
	if claimed, err := frontend.store.ClaimPresenting(ctx, uncertain); err != nil || !claimed {
		t.Fatalf("claim: %v %v", claimed, err)
	}
	for i := 0; i < 3; i++ {
		if n := DeliverRequests(ctx, frontend.cfg); n != 0 || len(frontend.inbox) != 0 {
			t.Fatalf("a post with an unknown outcome must not be repeated")
		}
	}
	if status := backend.ok("read", map[string]any{"request_id": uncertain}); !strings.Contains(status, "the outcome is not known") || !strings.Contains(status, "not posted again by itself") {
		t.Fatalf("the sender must be shown that the delivery is uncertain:\n%s", status)
	}

	// A post that the chat refused is certain: it failed. It is tried again, not at once.
	failed := idIn(t, backend.ok("ask", map[string]any{"to": "Frontend", "body": "A second message."}))
	frontend.inboxDown = true
	if n := DeliverRequests(ctx, frontend.cfg); n != 0 {
		t.Fatalf("with the inbox down nothing is posted")
	}
	frontend.inboxDown = false
	if n := DeliverRequests(ctx, frontend.cfg); n != 0 {
		t.Fatalf("a failed post is not retried at once")
	}
	// A minute passes: the attempt and its failure both lie a minute back.
	if _, err := frontend.store.Exec(ctx, `UPDATE receipts SET at_ms = at_ms - 60000 WHERE message_id = ? AND state IN ('presenting', 'present_failed')`, failed); err != nil {
		t.Fatal(err)
	}
	if n := DeliverRequests(ctx, frontend.cfg); n != 1 || len(frontend.inbox) != 1 || !strings.Contains(frontend.inbox[0], "A second message.") {
		t.Fatalf("after the pause the failed post is tried again, and only that one: %d posted, inbox %q", n, frontend.inbox)
	}
}

// A name points to one exact chat. It moves in one way only: the chat that
// should have it takes it, where the user says so. A sending chat cannot
// move it. Otherwise a choice the user made from a list before they named
// the right chat themselves would take the name away from it again. Requests
// already made keep the chat they were addressed to.
func TestANameMovesOnlyWhereTheUserSaysIt(t *testing.T) {
	backend, frontend := twoProjects(t)
	ctx := context.Background()
	newer := connectIn(t, filepath.Join(filepath.Dir(backend.cfg.DataDir), "dengon.db"), "claude", "cccccccc-chat-frontend-2", "/work/frontend")
	backend.store.Touch(ctx, newer.party, "/work/frontend", "desk-1", "running")

	first := idIn(t, backend.ok("ask", map[string]any{"to": frontend.party.String(), "name": "Frontend", "body": "For the first chat."}))
	// Two chats seen in the same folder: the tool can only say which has a
	// name, and that is all a person has to go by.
	chats := backend.ok("read", map[string]any{"chats": true})
	for _, want := range []string{"This chat has no name yet for other chats", "Its id is claude:aaaaaaaa-chat-backend",
		"- \"Frontend\" · Claude chat · in /work/frontend · seen running in the last three minutes\n  id claude:bbbbbbbb-chat-frontend",
		"- no name · Claude chat · in /work/frontend · seen running in the last three minutes\n  id claude:cccccccc-chat-frontend-2",
		"A chat's names, in quotes, are what the user called it"} {
		if !strings.Contains(chats, want) {
			t.Fatalf("the list of chats lacks %q:\n%s", want, chats)
		}
	}

	// The sending chat acts on an older choice and names another chat Frontend: refused, nothing stored.
	before, _, _ := backend.store.Counts(ctx)
	stale := backend.refused("ask", map[string]any{"to": newer.party.String(), "name": "Frontend", "body": "For the newer chat."})
	for _, want := range []string{`The name "Frontend" already belongs to the Claude chat "Frontend" (claude:bbbbbbbb-chat-frontend`, "nothing was stored or sent", "a name is not moved from here", `"you are Frontend"`} {
		if !strings.Contains(stale, want) {
			t.Fatalf("the refusal lacks %q:\n%s", want, stale)
		}
	}
	if chat, _, _ := backend.store.Named(ctx, "Frontend"); chat != frontend.party {
		t.Fatalf("the name must stay with the chat that has it, got %v", chat)
	}
	if after, _, _ := backend.store.Counts(ctx); after != before {
		t.Fatal("a refused naming must store nothing")
	}
	// Naming the chat that already has the name is no move, and is fine.
	backend.ok("ask", map[string]any{"to": frontend.party.String(), "name": "frontend", "body": "Again for the first chat."})

	// The user says it in the newer chat: the name moves, and the chat says from where.
	moved := newer.ok("who", map[string]any{"call_me": "Frontend"})
	if !strings.Contains(moved, `The name pointed to the Claude chat (claude:bbbbbbbb-chat-frontend, working in /work/frontend on desk-1) before`) {
		t.Fatalf("taking a name over must be said plainly:\n%s", moved)
	}
	if got, _ := backend.store.Get(ctx, first); got.Reviewer != frontend.party {
		t.Fatalf("a request already made keeps its destination: %+v", got.Reviewer)
	}
	third := idIn(t, backend.ok("ask", map[string]any{"to": "Frontend", "body": "By name, afterwards."}))
	if got, _ := backend.store.Get(ctx, third); got.Reviewer != newer.party {
		t.Fatalf("after the move the name leads to the newer chat: %+v", got.Reviewer)
	}
	if text := backend.refused("ask", map[string]any{"to": frontend.party.String(), "name": "has:colon", "body": "x"}); !strings.Contains(text, "cannot be used") {
		t.Fatalf("a name with a colon must be refused:\n%s", text)
	}

	// A chat that has no inbox can take a name, and is told plainly that
	// nothing can be delivered to it as it runs now.
	deaf := backend.cfg
	deaf.Post = nil
	deaf.Getenv = func(key string) string {
		if key == "CLAUDE_CODE_SESSION_ID" {
			return "dddddddd-no-inbox"
		}
		return ""
	}
	result, _, _ := (&handlers{cfg: deaf}).who(ctx, nil, whoInput{CallMe: "Quiet"})
	said := result.Content[0].(*mcp.TextContent).Text
	if !strings.Contains(said, `This chat is now called "Quiet", but it cannot receive anything`) || strings.Contains(said, "it will receive what they send") {
		t.Fatalf("a chat without an inbox must not be promised delivery:\n%s", said)
	}
	if chat, known, _ := backend.store.Named(ctx, "Quiet"); !known || chat.Session != "dddddddd-no-inbox" {
		t.Fatalf("it keeps the name all the same: %v %v", chat, known)
	}
}

// A name is given together with
// the id of the chat the user chose. Given without one, it would name
// whatever the call resolves to, such as the paired Codex reviewer, send the
// handoff there, and take later messages under that name with it.
func TestANameIsGivenOnlyWithTheIdOfTheChosenChat(t *testing.T) {
	backend, frontend := twoProjects(t)
	sent := backend.acceptQueue()
	ctx := context.Background()
	backend.ok("ask", map[string]any{"to": "codex:thread-r", "body": "An opinion, please."}) // a reviewer is paired
	backend.store.SetName(ctx, "Frontend", frontend.party)
	requests, _, _ := backend.store.Counts(ctx)
	messages := len(*sent)

	for _, call := range []map[string]any{
		{"name": "Frontend", "body": "The handoff."},
		{"to": "Frontend", "name": "Another name", "body": "The handoff."},
	} {
		refusal := backend.refused("ask", call)
		if !strings.Contains(refusal, "has no chat id in `to`") || !strings.Contains(refusal, "nothing was stored or sent") {
			t.Fatalf("a name without the chosen chat's id must be refused (%v):\n%s", call, refusal)
		}
	}
	if chat, _, _ := backend.store.Named(ctx, "Frontend"); chat != frontend.party {
		t.Fatalf("the name must still point to the chat the user chose, got %v", chat)
	}
	if _, known, _ := backend.store.Named(ctx, "Another name"); known {
		t.Fatal("no name may be created by a refused call")
	}
	if after, _, _ := backend.store.Counts(ctx); after != requests || len(*sent) != messages {
		t.Fatalf("nothing may be stored or sent to the reviewer: %d requests, %d messages", after, len(*sent))
	}
	// A note goes to a Claude chat only: a Codex chat answers whatever it is sent.
	if text := backend.refused("ask", map[string]any{"body": "For your information.", "on_reply": "none"}); !strings.Contains(text, "A note can be sent to a Claude chat only") {
		t.Fatalf("a note to a Codex chat must be refused:\n%s", text)
	}
}

// A chat that was busy when a message came looks it up later with `read`. It
// must get back what it was sent: who asked, the frozen files with their
// revisions, and how to answer. The working file may have changed since.
func TestTheReceivingChatCanLookAHandoffUpAgainInFull(t *testing.T) {
	backend, frontend := twoProjects(t)
	ctx := context.Background()
	backend.store.SetName(ctx, "Frontend", frontend.party)
	contract := filepath.Join(t.TempDir(), "contract.md")
	os.WriteFile(contract, []byte("contract v0.7\n"), 0o644)
	id := idIn(t, backend.ok("ask", map[string]any{"to": "Frontend", "body": "Check stage 4.", "files": []string{contract}}))
	DeliverRequests(ctx, frontend.cfg)
	os.WriteFile(contract, []byte("contract v0.8, changed since\n"), 0o644)

	again := frontend.ok("read", map[string]any{"request_id": id})
	for _, want := range []string{
		"From: the Claude chat claude:aaaaaaaa-chat-backend, working in /work/backend on desk-1.",
		"Check stage 4.",
		filepath.Join("snapshots", id, "01-contract.md"),
		"sha256 ",
		"call the `reply` tool with request_id " + id,
	} {
		if !strings.Contains(again, want) {
			t.Fatalf("looked up again, the handoff lacks %q:\n%s", want, again)
		}
	}
	if frozen, _ := os.ReadFile(filepath.Join(frontend.cfg.DataDir, "snapshots", id, "01-contract.md")); string(frozen) != "contract v0.7\n" {
		t.Fatalf("the frozen copy must still be the revision that was sent: %q", frozen)
	}
	frontend.ok("reply", map[string]any{"request_id": id, "body": "Confirmed."})
	if after := frontend.ok("read", map[string]any{"request_id": id}); !strings.Contains(after, "This chat answered it at") {
		t.Fatalf("after replying, the lookup says so:\n%s", after)
	}
}

// A request that was stored and then not handed over, because of an
// interruption or because its files could not be saved, is taken up again
// by a retry of the same call. It must not be left stranded while the report
// says it is on its way.
func TestAnInterruptedHandoverIsTakenUpAgain(t *testing.T) {
	backend, frontend := twoProjects(t)
	ctx := context.Background()
	backend.store.SetName(ctx, "Frontend", frontend.party)

	// An earlier build claimed the send and was interrupted before finishing it.
	stuck, _, err := backend.store.CreatePlainRequest(ctx, backend.party, frontend.party, "/work/backend", "A question that got stuck.", nil, store.OnReplyHold)
	if err != nil {
		t.Fatal(err)
	}
	backend.store.ClaimSubmission(ctx, stuck.ID)
	if n := DeliverRequests(ctx, frontend.cfg); n != 0 {
		t.Fatalf("a request that was never handed over is not posted")
	}
	retried := backend.ok("ask", map[string]any{"to": "Frontend", "body": "A question that got stuck."})
	if !strings.Contains(retried, stuck.ID) {
		t.Fatalf("the retry must take up the same request:\n%s", retried)
	}
	if n := DeliverRequests(ctx, frontend.cfg); n != 1 || !strings.Contains(frontend.inbox[0], "A question that got stuck.") {
		t.Fatalf("after the retry the request is posted: %d posted, inbox %q", n, frontend.inbox)
	}
	// Handing over twice changes nothing: it is not posted a second time.
	backend.ok("ask", map[string]any{"to": "Frontend", "body": "A question that got stuck."})
	if n := DeliverRequests(ctx, frontend.cfg); n != 0 || len(frontend.inbox) != 1 {
		t.Fatalf("a request is posted once however often the call is retried")
	}

	// A note whose frozen copy could not be saved at first.
	contract := filepath.Join(t.TempDir(), "contract.md")
	os.WriteFile(contract, []byte("contract v0.7\n"), 0o644)
	blocked := filepath.Join(backend.cfg.DataDir, "snapshots")
	os.RemoveAll(blocked)
	os.MkdirAll(filepath.Dir(blocked), 0o700)
	os.WriteFile(blocked, []byte("in the way"), 0o600) // a file where the folder has to be
	note := map[string]any{"to": "Frontend", "body": "v0.7 for reference.", "files": []string{contract}, "on_reply": "none"}
	failed := backend.refused("ask", note)
	if !strings.Contains(failed, "is stored but was not sent") {
		t.Fatalf("with the storage blocked the note is stored and not sent:\n%s", failed)
	}
	if n := DeliverRequests(ctx, frontend.cfg); n != 0 {
		t.Fatalf("a note that was not handed over is not posted")
	}
	os.Remove(blocked)
	if text := backend.ok("ask", note); !strings.Contains(text, idIn(t, failed)) || !strings.Contains(text, "It is a note") {
		t.Fatalf("once the storage works, the retry sends the same note:\n%s", text)
	}
	if n := DeliverRequests(ctx, frontend.cfg); n != 1 || !strings.Contains(frontend.inbox[1], "v0.7 for reference.") {
		t.Fatalf("the note is then posted: %d posted", n)
	}
}

// A reviewer chat that last had a turn a day or more ago is still the one a
// person means when they come back to a project. A list limited by age leaves
// it out, although it may be open in the editor, and sends the person looking
// for a fault. So the lists are cut by number, not by age, and say what makes
// a chat appear in them.
func TestAChatLastUsedDaysAgoIsStillOffered(t *testing.T) {
	db := filepath.Join(t.TempDir(), "dengon.db")
	asker := connect(t, db, "claude", "claude-chat-1")
	ctx := context.Background()
	asker.titles = map[string]string{"thread-review": "Project review venue", "thread-test": "Respond to greeting"}
	asker.store.Touch(ctx, store.Party{Host: "codex", Session: "thread-review"}, "/project", "desk-1", "Stop")
	asker.store.Touch(ctx, store.Party{Host: "codex", Session: "thread-test"}, "/project", "desk-1", "Stop")
	// The reviewer was last used three days ago, the test chat yesterday evening.
	for session, hours := range map[string]int{"thread-review": 72, "thread-test": 16} {
		if _, err := asker.store.Exec(ctx, `UPDATE presence SET last_seen_ms = last_seen_ms - ? WHERE session = ?`, hours*3600*1000, session); err != nil {
			t.Fatal(err)
		}
	}
	list := asker.refused("ask", map[string]any{"body": "question"})
	review, test := strings.Index(list, "codex:thread-review"), strings.Index(list, "codex:thread-test")
	if review < 0 || test < 0 || test > review {
		t.Fatalf("both chats are offered, the more recent first, however long ago the other was used:\n%s", list)
	}
	if !strings.Contains(list, "Project review venue") || !strings.Contains(list, "A chat that should be here and is not") || !strings.Contains(list, "sends any message in it") {
		t.Fatalf("the list names the chat by its title and says what makes a chat appear:\n%s", list)
	}
	if strings.Contains(list, "last day") {
		t.Fatalf("the list must not speak of the last day any more:\n%s", list)
	}

	// A project with many chats: the list stops at a number and says so.
	for i := 0; i < listedChats+3; i++ {
		asker.store.Touch(ctx, store.Party{Host: "codex", Session: fmt.Sprintf("thread-extra-%02d", i)}, "/project", "desk-1", "Stop")
	}
	long := asker.refused("ask", map[string]any{"body": "question"})
	if strings.Count(long, "\n  id codex:") != listedChats || !strings.Contains(long, "5 more chats without a name, seen longer ago, are not shown") {
		t.Fatalf("the list shows the %d most recent and says how many are left out:\n%s", listedChats, long)
	}
	// Named by its id, a chat that is not shown can still be asked.
	if text := asker.ok("ask", map[string]any{"to": "codex:thread-review", "body": "question"}); !strings.Contains(text, `"Project review venue"`) {
		t.Fatalf("an older chat can still be chosen by its id:\n%s", text)
	}

	// The same for the Claude chats of this computer: a chat the user has
	// named is offered however long ago it ran. One that is not running and
	// has no name gives a person nothing to know it by, and is only counted.
	old := store.Party{Host: "claude", Session: "dddddddd-old-chat"}
	nameless := store.Party{Host: "claude", Session: "eeeeeeee-nameless"}
	for _, chat := range []store.Party{old, nameless} {
		asker.store.Touch(ctx, chat, "/work/frontend", "desk-1", "running")
		asker.store.Exec(ctx, `UPDATE presence SET last_seen_ms = last_seen_ms - ? WHERE session = ?`, 5*24*3600*1000, chat.Session)
	}
	asker.store.SetName(ctx, "Billing", old)
	chats := asker.refused("ask", map[string]any{"to": "Frontend", "body": "x"})
	if !strings.Contains(chats, "- \"Billing\" · Claude chat · in /work/frontend · last seen running ") || !strings.Contains(chats, "id claude:dddddddd-old-chat") || strings.Contains(chats, "last day") {
		t.Fatalf("a named Claude chat that last ran days ago is still offered:\n%s", chats)
	}
	if strings.Contains(chats, "eeeeeeee-nameless") || !strings.Contains(chats, "1 chat is not listed, having no name and either not seen running lately") {
		t.Fatalf("a chat that is not running and has no name is counted, not listed:\n%s", chats)
	}
	// The chat this one reviews with is marked as that.
	if !strings.Contains(chats, "· this chat's reviewer\n  id codex:thread-review") {
		t.Fatalf("this chat's reviewer is shown and marked:\n%s", chats)
	}
}

// A person with several chat tabs open in a project knows them by their
// titles, and an id means nothing to them. The dependable way to say which
// chat is meant is to say it in that chat: "you are Frontend". The chat takes
// the name itself, and the other chat sends to it with no list and no id.
func TestAChatTakesTheNameTheUserGivesIt(t *testing.T) {
	backend, frontend := twoProjects(t)
	ctx := context.Background()

	// In the chat the user means: "you are Frontend".
	named := frontend.ok("who", map[string]any{"call_me": "Frontend"})
	if !strings.Contains(named, `This chat is now called "Frontend"`) || strings.Contains(named, "pointed to") {
		t.Fatalf("the chat takes the name:\n%s", named)
	}
	if text := frontend.ok("who", nil); !strings.Contains(text, "This chat is called Frontend for other chats") {
		t.Fatalf("the chat knows its name:\n%s", text)
	}
	// In the other chat: "send this to Frontend". No list, no id.
	sent := backend.ok("ask", map[string]any{"to": "Frontend", "body": "Check stage 5."})
	if !strings.Contains(sent, `the Claude chat "Frontend" (claude:bbbbbbbb-chat-frontend, working in /work/frontend on desk-1)`) {
		t.Fatalf("the message goes to the chat that took the name:\n%s", sent)
	}
	if n := DeliverRequests(ctx, frontend.cfg); n != 1 || !strings.Contains(frontend.inbox[0], "Check stage 5.") {
		t.Fatalf("and arrives there: %d posted", n)
	}
	// The sender can name itself too, and the receiving chat then sees who wrote.
	backend.ok("who", map[string]any{"call_me": "backend"})
	backend.ok("ask", map[string]any{"to": "Frontend", "body": "And stage 6.", "on_reply": "none"})
	DeliverRequests(ctx, frontend.cfg)
	if got := frontend.inbox[len(frontend.inbox)-1]; !strings.Contains(got, `From: the Claude chat "backend" (claude:aaaaaaaa-chat-backend)`) {
		t.Fatalf("the receiving chat is told the sender's name:\n%s", got)
	}

	// A new chat in the same project takes the name over: said in that chat.
	newer := connectIn(t, filepath.Join(filepath.Dir(frontend.cfg.DataDir), "dengon.db"), "claude", "cccccccc-chat-frontend-2", "/work/frontend")
	moved := newer.ok("who", map[string]any{"call_me": "frontend"})
	if !strings.Contains(moved, `The name pointed to the Claude chat (claude:bbbbbbbb-chat-frontend, working in /work/frontend on desk-1) before`) || !strings.Contains(moved, "Tell the user that it moved") {
		t.Fatalf("taking a name another chat holds must be said plainly:\n%s", moved)
	}
	next := idIn(t, backend.ok("ask", map[string]any{"to": "Frontend", "body": "After the move."}))
	if got, _ := backend.store.Get(ctx, next); got.Reviewer != newer.party {
		t.Fatalf("after the move the name leads to the newer chat: %v", got.Reviewer)
	}
	// A name that cannot be one is refused and changes nothing.
	if text := newer.refused("who", map[string]any{"call_me": "has:colon"}); !strings.Contains(text, "Nothing was changed") {
		t.Fatalf("a name with a colon must be refused:\n%s", text)
	}
}

// The user knows a chat by the title on its tab. Where that title can be
// had, the list offers chats by it, and a chat that was written to before is
// also shown with what was last said. A title is only ever shown: it is not
// an address, and nothing is sent to a chat because of its title.
func TestChatsAreOfferedByTheTitleOnTheirTab(t *testing.T) {
	backend, frontend := twoProjects(t)
	ctx := context.Background()
	other := store.Party{Host: "claude", Session: "cccccccc-chat-php"}
	backend.store.Touch(ctx, other, "/work/frontend", "desk-1", "running")
	backend.tabTitles = map[string]string{frontend.party.Session: "Checkout redesign, stage 2", other.Session: "Upgrade handoff"}

	list := backend.refused("ask", map[string]any{"to": "Frontend", "body": "Check stage 5."})
	for _, want := range []string{
		`- no name · Claude chat · "Checkout redesign, stage 2" on its tab · in /work/frontend · seen running in the last three minutes` + "\n  id claude:bbbbbbbb-chat-frontend",
		`- no name · Claude chat · "Upgrade handoff" on its tab`,
		"offering the chats by name and title, never by id",
		"the title is what its tab shows",
	} {
		if !strings.Contains(list, want) {
			t.Fatalf("the list lacks %q:\n%s", want, list)
		}
	}
	// A title is not an address: sending to it finds nobody, and sends nothing.
	if text := backend.refused("ask", map[string]any{"to": "Upgrade handoff", "body": "x"}); !strings.Contains(text, `No chat is called "Upgrade handoff", so nothing was sent`) {
		t.Fatalf("a title must not work as a destination:\n%s", text)
	}
	if requests, _, _ := backend.store.Counts(ctx); requests != 0 {
		t.Fatalf("nothing may be stored, found %d", requests)
	}

	// The user picks by title; the chat gets its name; the report names it both ways.
	sent := backend.ok("ask", map[string]any{"to": frontend.party.String(), "name": "Frontend", "body": "Check stage 5 of the contract.\nMore detail below."})
	if !strings.Contains(sent, `the Claude chat "Frontend" (claude:bbbbbbbb-chat-frontend, working in /work/frontend on desk-1, "Checkout redesign, stage 2" on its tab)`) {
		t.Fatalf("the report says which chat it went to, by name and by title:\n%s", sent)
	}
	// From now on the list also says what was last exchanged with that chat.
	again := backend.ok("who", nil)
	if !strings.Contains(again, `- "Frontend" · Claude chat · "Checkout redesign, stage 2" on its tab ·`) || !strings.Contains(again, "latest request between the two, from this chat to it, ") || !strings.Contains(again, ": Check stage 5 of the contract.") {
		t.Fatalf("a chat written to before is shown with what was last said:\n%s", again)
	}
	if strings.Contains(again, "More detail below") {
		t.Fatalf("only the first line of the last message is shown:\n%s", again)
	}
	// Seen from the other side, the direction is the other way round.
	if mine := frontend.ok("who", nil); !strings.Contains(mine, "latest request between the two, from it to this chat, ") {
		t.Fatalf("the receiving chat sees the same request from its side:\n%s", mine)
	}
	// A reply is not a request: after the other chat has answered, the entry
	// still describes the request and does not claim who spoke last.
	DeliverRequests(ctx, frontend.cfg)
	for _, request := range mustPending(t, backend) {
		frontend.ok("reply", map[string]any{"request_id": request, "body": "Confirmed."})
	}
	if after := backend.ok("who", nil); !strings.Contains(after, "latest request between the two, from this chat to it, ") || strings.Contains(after, "last wrote") {
		t.Fatalf("the entry names the latest request, whoever spoke last:\n%s", after)
	}
	// With no title to be had, the list is what it was.
	backend.tabTitles = nil
	if plain := backend.ok("who", nil); strings.Contains(plain, "on its tab") || !strings.Contains(plain, `- "Frontend" · Claude chat · in /work/frontend · seen running`) {
		t.Fatalf("without titles the list falls back to name, state and folder:\n%s", plain)
	}
}

// The tool keeps one record of each call, for seeing in real use where it
// gets in the way. The record says which tool, which chat, sizes, and whether
// the tool refused, with a fixed reason. It never holds anything a person or
// an agent wrote: not a message, not a name given to a chat, not a title, not
// a value sent in a field, and not the tool's own message, which quotes them.
func TestTheRecordOfCallsHoldsNothingAnybodyWrote(t *testing.T) {
	backend, frontend := twoProjects(t)
	ctx := context.Background()
	// Each of these is put somewhere a careless record would pick it up.
	const inBody, inAnswer, inName, inTitle, inField, inPath = "MARK-body", "MARK-answer", "MARK-name", "MARK-title", "MARK-field", "MARK-path"
	backend.tabTitles = map[string]string{frontend.party.Session: "A tab called " + inTitle}
	other := store.Party{Host: "claude", Session: "cccccccc-chat-other"}
	backend.store.Touch(ctx, other, "/work/frontend", "desk-1", "running")

	reasons := []string{}
	refuse := func(c *chat, tool string, args map[string]any, want string) {
		t.Helper()
		c.refused(tool, args)
		record := c.calls[len(c.calls)-1]
		if record["refused"] != true || record["reason"] != want {
			t.Fatalf("%s %v: want the reason %q, recorded %v", tool, args, want, record)
		}
		reasons = append(reasons, want)
	}
	// A name nobody has; the list in the refusal shows a chat by its title.
	refuse(backend, "ask", map[string]any{"to": inName, "body": inBody}, "unknown_name")
	frontend.ok("who", map[string]any{"call_me": inName})
	// Giving that name to another chat: the refusal names its holder, title and all.
	refuse(backend, "ask", map[string]any{"to": other.String(), "name": inName, "body": inBody}, "name_taken")
	refuse(backend, "ask", map[string]any{"to": inName, "body": inBody, "on_reply": inField}, "invalid_on_reply")
	refuse(backend, "ask", map[string]any{"to": inName, "body": inBody, "files": []string{"/nowhere/" + inPath}}, "file_problem")
	refuse(backend, "ask", map[string]any{"to": inName, "body": inBody, "go_ahead": inField}, "invalid_go_ahead")
	refuse(frontend, "who", map[string]any{"call_me": inName + ":with a colon"}, "invalid_name")
	id := idIn(t, backend.ok("ask", map[string]any{"to": inName, "body": inBody + ". With a second sentence."}))
	DeliverRequests(ctx, frontend.cfg)
	frontend.ok("read", map[string]any{"request_id": id})
	frontend.ok("reply", map[string]any{"request_id": id, "body": inAnswer})
	backend.ok("read", map[string]any{"request_id": id})
	backend.ok("who", nil)
	refuse(backend, "reply", map[string]any{"request_id": id, "body": inAnswer}, "not_the_addressed_chat")
	refuse(backend, "read", map[string]any{"request_id": inField}, "unknown_request")

	first := backend.calls[0]
	if first["tool"] != "ask" || first["to"] != "a name" || first["chat"] != backend.party.Session || first["project"] != "backend" || first["body_length"] != len(inBody) {
		t.Fatalf("a call is recorded by what kind of call it was and how big: %v", first)
	}
	if got := backend.calls[2]["on_reply"]; got != "invalid" {
		t.Fatalf("a value outside the known ones is recorded as invalid, not as sent: %v", got)
	}
	all := append(append([]map[string]any{}, backend.calls...), frontend.calls...)
	if len(all) != 14 {
		t.Fatalf("one record per call, found %d", len(all))
	}
	for _, record := range all {
		if _, has := record["said"]; has {
			t.Fatalf("the tool's own message must not be recorded: %v", record)
		}
		if record["refused"] == false {
			if _, has := record["reason"]; has {
				t.Fatalf("a call that succeeded has no reason: %v", record)
			}
		}
		line, _ := json.Marshal(record)
		if strings.Contains(string(line), "MARK-") {
			t.Fatalf("the record must hold nothing that was written: %s", line)
		}
	}
}

// Every refusal the tool can give carries a fixed reason, so that the record
// of calls can say why without quoting the message.
func TestEveryRefusalHasAFixedReason(t *testing.T) {
	source, err := os.ReadFile("server.go")
	if err != nil {
		t.Fatal(err)
	}
	calls := regexp.MustCompile(`failure\(([^,)]*)`).FindAllStringSubmatch(string(source), -1)
	fixed := regexp.MustCompile(`^"[a-z_]+"$`)
	found := 0
	for _, call := range calls {
		if call[1] == "reason" { // the definition itself
			continue
		}
		found++
		if !fixed.MatchString(call[1]) {
			t.Errorf("a refusal without a fixed reason: failure(%s, ...)", call[1])
		}
	}
	if found < 40 {
		t.Fatalf("expected to find the refusals in server.go, found %d", found)
	}
}

// A handoff left for a project, as a person uses it: "hand this to the
// forecasting project" in one chat, "pick up the handoff" in a chat of that
// project, whenever that suits. The message waits in the folder; the tool
// gives it to no chat, however many run there; one chat takes it; another
// can take it over when that is asked; and the sender sees each state.
func TestAHandoffLeftForAProjectFolder(t *testing.T) {
	db := filepath.Join(t.TempDir(), "dengon.db")
	folder := t.TempDir()
	sender := connectIn(t, db, "claude", "aaaaaaaa-chat-shop", "/work/shop")
	forecast := connectIn(t, db, "claude", "bbbbbbbb-chat-forecast", folder)
	second := connectIn(t, db, "claude", "cccccccc-chat-forecast-2", folder)
	outsider := connectIn(t, db, "claude", "dddddddd-chat-billing", "/work/billing")
	ctx := context.Background()
	for _, c := range []*chat{sender, forecast} {
		if err := c.store.Touch(ctx, c.party, c.cfg.Project, "desk-1", "running"); err != nil {
			t.Fatal(err)
		}
	}
	sender.tabTitles = map[string]string{forecast.party.Session: "Stage 1 backtest"}
	plan := filepath.Join(t.TempDir(), "plan.md")
	os.WriteFile(plan, []byte("stage 2 plan\n"), 0o644)
	where := canonical(folder)

	// What cannot be a destination: a path that is no folder, and a note.
	for to, want := range map[string]string{filepath.Join(folder, "missing"): "it does not exist", plan: "it is a file"} {
		if text := sender.refused("ask", map[string]any{"to": to, "body": "x"}); !strings.Contains(text, "is not a folder on this computer") || !strings.Contains(text, want) {
			t.Fatalf("a path that is no folder must be refused (%s):\n%s", want, text)
		}
	}
	if text := sender.refused("ask", map[string]any{"to": folder, "body": "For reference.", "on_reply": "none"}); !strings.Contains(text, "A note cannot be left for a project folder") {
		t.Fatalf("a note cannot wait for a folder:\n%s", text)
	}
	if requests, _, _ := sender.store.Counts(ctx); requests != 0 {
		t.Fatalf("nothing may be stored by a refused call, found %d", requests)
	}

	// Sent: it waits, and no chat is given it, though one runs in that folder.
	report := sender.ok("ask", map[string]any{"to": folder, "body": "Run the backtest for stage 2.\nThe plan is attached.", "files": []string{plan}, "on_reply": "wake"})
	id := idIn(t, report)
	if last := sender.calls[len(sender.calls)-1]; last["to"] != "a folder" || last["refused"] != false {
		t.Fatalf("the record of the call says that it went to a folder, and not which: %+v", last)
	}
	for _, want := range []string{
		"is stored for the project folder " + where,
		"the tool gives it to no chat",
		"tells that chat to pick up the handoff",
		`1 Claude chat was seen running in that folder in the last three minutes, among them "Stage 1 backtest". None of them has been given the message.`,
		"`read` with that id and withdraw takes it back",
		"The reply is posted into this chat by itself when it is recorded",
		"what it means for the work here",
	} {
		if !strings.Contains(report, want) {
			t.Fatalf("the report lacks %q:\n%s", want, report)
		}
	}
	for _, c := range []*chat{forecast, second, outsider} {
		if n := DeliverRequests(ctx, c.cfg); n != 0 || len(c.inbox) != 0 {
			t.Fatalf("a message for a folder is posted into no chat: %d posted into %s", n, c.party)
		}
	}
	status := sender.ok("read", map[string]any{"request_id": id})
	for _, want := range []string{"of the project folder " + where, "It waits in that folder and no chat has taken it yet", "It was sent less than a minute ago."} {
		if !strings.Contains(status, want) {
			t.Fatalf("the sender's view lacks %q:\n%s", want, status)
		}
	}

	// In the folder it is on offer; elsewhere it is not there at all.
	offer := forecast.ok("read", nil)
	if !strings.Contains(offer, "Left for this project folder and taken by no chat yet") || !strings.Contains(offer, "- request "+id+" from claude:aaaaaaaa-chat-shop, sent ") || !strings.Contains(offer, "Run the backtest for stage 2.") || strings.Contains(offer, "The plan is attached") {
		t.Fatalf("a chat of the folder is shown what waits there, by its first line:\n%s", offer)
	}
	for _, c := range []*chat{outsider, sender} {
		if text := c.ok("read", nil); strings.Contains(text, "Left for this project folder") {
			t.Fatalf("what waits for a folder is offered in that folder only:\n%s", text)
		}
	}
	for _, args := range []map[string]any{{"request_id": id}, {"request_id": id, "take": true}, {"request_id": id, "take_over": true}} {
		if text := outsider.refused("read", args); !strings.Contains(text, "There is no request with the id") {
			t.Fatalf("a chat of another folder can neither see nor take it:\n%s", text)
		}
	}

	// Looking is not taking.
	looked := forecast.ok("read", map[string]any{"request_id": id})
	for _, want := range []string{"left for this project folder (" + where + ")", "From: the Claude chat claude:aaaaaaaa-chat-shop, working in /work/shop on desk-1.", "The plan is attached.", filepath.Join("snapshots", id, "01-plan.md"), "looking at it here has changed nothing", "and take: it is then this chat's"} {
		if !strings.Contains(looked, want) {
			t.Fatalf("the message as shown before taking lacks %q:\n%s", want, looked)
		}
	}
	if strings.Contains(looked, "the `reply` tool") {
		t.Fatalf("a chat that has not taken a message is not asked to answer it:\n%s", looked)
	}
	if got, _ := sender.store.Get(ctx, id); got.Reviewer != store.FolderParty(where) {
		t.Fatalf("looking must change nothing: %+v", got.Reviewer)
	}
	if text := forecast.refused("reply", map[string]any{"request_id": id, "body": "Done."}); !strings.Contains(text, "waits for its folder and this chat has not taken it") {
		t.Fatalf("a chat cannot answer what it has not taken:\n%s", text)
	}

	// "Pick up the handoff."
	taken := forecast.ok("read", map[string]any{"request_id": id, "take": true})
	for _, want := range []string{"[dengon request " + id + "] Message from another chat", "Run the backtest for stage 2.", filepath.Join("snapshots", id, "01-plan.md"), "call the `reply` tool with request_id " + id, "This chat has taken request " + id + ". It is this chat's now"} {
		if !strings.Contains(taken, want) {
			t.Fatalf("taking gives the chat the message and how to answer, lacking %q:\n%s", want, taken)
		}
	}
	if n := DeliverRequests(ctx, forecast.cfg); n != 0 || len(forecast.inbox) != 0 {
		t.Fatalf("a message a chat took itself is not posted into it as well: %d", n)
	}
	if text := forecast.ok("read", map[string]any{"request_id": id, "take": true}); !strings.Contains(text, "This chat already holds request "+id) {
		t.Fatalf("taking twice changes nothing and says so:\n%s", text)
	}
	held := sender.ok("read", map[string]any{"request_id": id})
	if !strings.Contains(held, "of the project folder "+where+", where claude:bbbbbbbb-chat-forecast took it") || !strings.Contains(held, "It was taken by that chat, which has not replied yet.") {
		t.Fatalf("the sender sees which chat took it:\n%s", held)
	}
	if text := forecast.ok("read", nil); !strings.Contains(text, "Asked of this chat and not answered yet") || !strings.Contains(text, "- request "+id) || strings.Contains(text, "Left for this project folder") {
		t.Fatalf("for the chat that took it, it is a request it owes an answer to:\n%s", text)
	}
	if text := sender.refused("read", map[string]any{"request_id": id, "withdraw": true}); !strings.Contains(text, "has been taken by the Claude chat") || !strings.Contains(text, "taking it back would not stop the work") {
		t.Fatalf("a taken message cannot be withdrawn:\n%s", text)
	}

	// Another chat of the folder: it sees who holds it, and gets it only by taking it over.
	if text := second.ok("read", nil); !strings.Contains(text, "Taken by another chat of this folder and not answered yet") || !strings.Contains(text, "- request "+id+" from claude:aaaaaaaa-chat-shop, taken by claude:bbbbbbbb-chat-forecast at ") {
		t.Fatalf("another chat of the folder sees that it is taken, and by which chat:\n%s", text)
	}
	if text := second.refused("read", map[string]any{"request_id": id, "take": true}); !strings.Contains(text, "was taken by the Claude chat (claude:bbbbbbbb-chat-forecast") || !strings.Contains(text, "so it was not taken again") || !strings.Contains(text, "and take_over") {
		t.Fatalf("a held message is not taken by accident:\n%s", text)
	}
	over := second.ok("read", map[string]any{"request_id": id, "take_over": true})
	if !strings.Contains(over, "[dengon request "+id+"]") || !strings.Contains(over, "has taken request "+id+" over from the Claude chat (claude:bbbbbbbb-chat-forecast") || !strings.Contains(over, "which can no longer answer it") {
		t.Fatalf("taking over moves the message and says from which chat:\n%s", over)
	}
	if text := forecast.refused("reply", map[string]any{"request_id": id, "body": "Too late."}); !strings.Contains(text, "is held by another chat of this folder now") {
		t.Fatalf("the chat it was taken from can no longer answer:\n%s", text)
	}

	// The answer goes back to the chat that asked, as for any request.
	second.ok("reply", map[string]any{"request_id": id, "body": "Backtest done: stage 2 holds."})
	if n := DeliverAnswers(ctx, sender.cfg); n != 1 || len(sender.inbox) != 1 || !strings.Contains(sender.inbox[0], "The other chat has replied to request "+id) || !strings.Contains(sender.inbox[0], "Backtest done: stage 2 holds.") {
		t.Fatalf("the reply is posted into the sending chat: %d posted, %q", n, sender.inbox)
	}
	if text := sender.refused("read", map[string]any{"request_id": id, "withdraw": true}); !strings.Contains(text, "already has its answer") {
		t.Fatalf("an answered message cannot be withdrawn:\n%s", text)
	}
	if text := forecast.refused("read", map[string]any{"request_id": id, "take_over": true}); !strings.Contains(text, "is already answered") {
		t.Fatalf("an answered message cannot be taken:\n%s", text)
	}
	if text := forecast.ok("read", map[string]any{"request_id": id}); !strings.Contains(text, "It was answered by claude:cccccccc-chat-forecast-2") || strings.Contains(text, "Backtest done") {
		t.Fatalf("a chat of the folder that neither sent nor answered sees that it is finished, not the answer:\n%s", text)
	}
}

// A folder reached through a link is the same folder: a message sent to
// either path is found by a chat that works under either path.
func TestAFolderReachedByALinkIsTheSameFolder(t *testing.T) {
	db := filepath.Join(t.TempDir(), "dengon.db")
	folder := t.TempDir()
	link := filepath.Join(t.TempDir(), "forecast")
	if err := os.Symlink(folder, link); err != nil {
		t.Skip("links cannot be made here: " + err.Error())
	}
	sender := connectIn(t, db, "claude", "aaaaaaaa-chat-shop", "/work/shop")
	direct := connectIn(t, db, "claude", "bbbbbbbb-chat-direct", folder)
	linked := connectIn(t, db, "claude", "cccccccc-chat-linked", link)

	report := sender.ok("ask", map[string]any{"to": link, "body": "Run the backtest."})
	id := idIn(t, report)
	if !strings.Contains(report, "is stored for the project folder "+canonical(folder)+".") {
		t.Fatalf("the folder is stored under its one real path:\n%s", report)
	}
	for _, c := range []*chat{direct, linked} {
		if text := c.ok("read", nil); !strings.Contains(text, "- request "+id) {
			t.Fatalf("a chat working under either path is offered the message (%s):\n%s", c.cfg.Project, text)
		}
	}
	if text := linked.ok("read", map[string]any{"request_id": id, "take": true}); !strings.Contains(text, "This chat has taken request "+id) {
		t.Fatalf("and can take it:\n%s", text)
	}
}

// The sender takes a handoff back while it waits in its folder. After that
// nobody is offered it and nobody can take it.
func TestAHandoffThatWaitsCanBeWithdrawn(t *testing.T) {
	db := filepath.Join(t.TempDir(), "dengon.db")
	folder := t.TempDir()
	sender := connectIn(t, db, "claude", "aaaaaaaa-chat-shop", "/work/shop")
	forecast := connectIn(t, db, "claude", "bbbbbbbb-chat-forecast", folder)
	ctx := context.Background()
	forecast.store.Touch(ctx, forecast.party, folder, "desk-1", "running")

	// A chat can leave something for its own folder, for whichever chat is
	// next there. It is not offered to the chat that sent it.
	own := idIn(t, forecast.ok("ask", map[string]any{"to": folder, "body": "For whoever works here next."}))
	if text := forecast.ok("read", nil); strings.Contains(text, "Left for this project folder") || !strings.Contains(text, "Held: request "+own+", asked ") || !strings.Contains(text, " of the project folder "+canonical(folder)+". It waits in that folder") {
		t.Fatalf("a chat is not offered its own message; it sees it as a request it sent:\n%s", text)
	}
	forecast.ok("read", map[string]any{"request_id": own, "withdraw": true})

	id := idIn(t, sender.ok("ask", map[string]any{"to": folder, "body": "Run the backtest."}))
	if text := forecast.refused("read", map[string]any{"request_id": id, "withdraw": true}); !strings.Contains(text, "Only the chat that sent request "+id+" can withdraw it") {
		t.Fatalf("only the sender withdraws:\n%s", text)
	}
	for _, args := range []map[string]any{{"withdraw": true}, {"take": true}, {"take_over": true}} {
		if text := sender.refused("read", args); !strings.Contains(text, "Name the request") {
			t.Fatalf("these need a request id:\n%s", text)
		}
	}
	if text := sender.refused("read", map[string]any{"request_id": id, "take": true}); !strings.Contains(text, "A chat does not take its own request") {
		t.Fatalf("a chat does not take its own request:\n%s", text)
	}
	done := sender.ok("read", map[string]any{"request_id": id, "withdraw": true})
	if !strings.Contains(done, "Request "+id+" is withdrawn") || !strings.Contains(done, "no chat can take it") {
		t.Fatalf("the withdrawal is confirmed:\n%s", done)
	}
	if text := forecast.ok("read", nil); strings.Contains(text, id) {
		t.Fatalf("a withdrawn message is no longer offered:\n%s", text)
	}
	if text := forecast.refused("read", map[string]any{"request_id": id, "take": true}); !strings.Contains(text, "was withdrawn by the chat that sent it") {
		t.Fatalf("a withdrawn message cannot be taken:\n%s", text)
	}
	if text := forecast.ok("read", map[string]any{"request_id": id}); !strings.Contains(text, "It was withdrawn by the chat that sent it. There is nothing to take.") {
		t.Fatalf("looked at, a withdrawn message says so:\n%s", text)
	}
	if text := sender.ok("read", nil); !strings.Contains(text, "Nothing is waiting for this chat") {
		t.Fatalf("for its sender a withdrawn message is finished:\n%s", text)
	}
	if text := sender.ok("read", map[string]any{"request_id": id}); !strings.Contains(text, "It was withdrawn by the chat that sent it") || strings.Contains(text, "It was sent") {
		t.Fatalf("by its id it is still there, as withdrawn:\n%s", text)
	}

	// A message sent to one chat is that chat's from the start: it is neither taken nor withdrawn.
	sender.store.SetName(ctx, "Forecast", forecast.party)
	direct := idIn(t, sender.ok("ask", map[string]any{"to": "Forecast", "body": "For one chat."}))
	if text := sender.refused("read", map[string]any{"request_id": direct, "withdraw": true}); !strings.Contains(text, "was sent to a chat and not left for a folder, so it cannot be withdrawn") {
		t.Fatalf("a message to a chat is not withdrawn:\n%s", text)
	}
	if text := forecast.refused("read", map[string]any{"request_id": direct, "take": true}); !strings.Contains(text, "was sent to one chat and not left for a folder, so there is nothing to take") {
		t.Fatalf("a message to a chat is not taken:\n%s", text)
	}
}

// A request can enter a chat and never be answered there. The chat that
// waits for it is reminded when it next sends something: by age and by how
// far the request got. Fresh requests, held ones and answered ones are left out.
func TestAnUnansweredRequestIsMentionedWhenTheChatSendsAgain(t *testing.T) {
	db := filepath.Join(t.TempDir(), "dengon.db")
	asker := connect(t, db, "claude", "claude-chat-1")
	asker.acceptQueue()
	ctx := context.Background()
	reviewer := store.Party{Host: "codex", Session: "thread-r"}
	age := func(id string, by time.Duration) {
		t.Helper()
		if _, err := asker.store.Exec(ctx, `UPDATE messages SET created_ms = created_ms - ? WHERE id = ?`, by.Milliseconds(), id); err != nil {
			t.Fatal(err)
		}
	}
	silent := idIn(t, asker.ok("ask", map[string]any{"to": "codex:thread-r", "body": "First question.", "on_reply": "wake"}))
	held := idIn(t, asker.ok("ask", map[string]any{"body": "A held question.", "on_reply": "hold"}))
	answered := idIn(t, asker.ok("ask", map[string]any{"body": "An answered question.", "on_reply": "wake"}))
	for _, id := range []string{silent, held, answered} {
		age(id, 2*time.Hour+10*time.Minute)
	}
	asker.store.StoreAnswer(ctx, answered, reviewer, "Fine.")
	// The limit on plain requests counts by time, and these are old now.
	fresh := asker.ok("ask", map[string]any{"body": "A new question.", "on_reply": "wake"})
	if !strings.Contains(fresh, "Earlier requests of this chat that asked to be told and have no answer yet:\n- request "+silent+" to codex:thread-r, sent 2 hours 10 minutes ago: ") {
		t.Fatalf("a request that got no answer is mentioned with its age and state:\n%s", fresh)
	}
	if strings.Contains(fresh, held) || strings.Contains(fresh, answered) || strings.Count(fresh, "- request ") != 1 {
		t.Fatalf("held, answered and the new request itself are not mentioned:\n%s", fresh)
	}
	if text := asker.ok("read", map[string]any{"request_id": silent}); !strings.Contains(text, "It was sent 2 hours 10 minutes ago.") {
		t.Fatalf("looked up, an unanswered request says how long it has waited:\n%s", text)
	}
	// Soon after sending there is nothing to mention.
	quiet := connect(t, db, "claude", "claude-chat-2")
	quiet.acceptQueue()
	quiet.ok("ask", map[string]any{"to": "codex:thread-r", "body": "One.", "on_reply": "wake"})
	if text := quiet.ok("ask", map[string]any{"body": "Two.", "on_reply": "wake"}); strings.Contains(text, "Earlier requests") {
		t.Fatalf("a request sent a moment ago is not overdue:\n%s", text)
	}
}

// A new chat is shown the names of the tools and what the server says of
// itself, and nothing else until the agent goes looking. So the server says
// what it is for, in a few lines: without that, a user who asks to pick up a
// handoff has the agent searching the project for a file. It also says where
// it is not meant. And the tool that picks a handoff up says so at the start
// of its description, which is the part a search reads.
func TestTheServerSaysWhatItIsFor(t *testing.T) {
	db := filepath.Join(t.TempDir(), "dengon.db")
	claude := connect(t, db, "claude", "claude-chat-1")
	codex := connect(t, db, "codex", "thread-1")

	said := claude.session.InitializeResult().Instructions
	for _, want := range []string{
		"Dengon carries messages and handoffs between this chat and the user's other agent chats",
		"another agent's opinion or review",
		"hands work to another chat or another project",
		"what is waiting or whether another chat has answered",
		"pick up a handoff that another chat left for this project",
		"A handoff that the user names as a file or a path is that file, not a Dengon message.",
		"`ask`", "`read`", "`reply`", "`who`",
	} {
		if !strings.Contains(said, want) {
			t.Fatalf("what the server says of itself lacks %q:\n%s", want, said)
		}
	}
	if len(said) > 1200 {
		t.Fatalf("it is meant to be a few lines, and an editor cuts what is long: %d characters", len(said))
	}
	// A Codex chat cannot pick up what was left for a folder, so it is not told that it can.
	if theirs := codex.session.InitializeResult().Instructions; !strings.Contains(theirs, "another agent's opinion or review") || strings.Contains(theirs, "pick up a handoff that another chat left") {
		t.Fatalf("a Codex chat is told what it can do and no more:\n%s", theirs)
	}

	tools, err := claude.session.ListTools(context.Background(), nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, tool := range tools.Tools {
		if tool.Name == "read" && !strings.HasPrefix(tool.Description, "Find messages and replies for this chat, and list or pick up handoffs") {
			t.Fatalf("the description of read must open with what a search would look for:\n%s", tool.Description)
		}
	}
}

// mustPending returns the ids of the requests a chat has sent that are not
// finished yet.
func mustPending(t *testing.T, c *chat) []string {
	t.Helper()
	pending, err := c.store.Pending(context.Background(), c.party)
	if err != nil {
		t.Fatal(err)
	}
	var ids []string
	for _, request := range pending {
		if request.Answer == nil {
			ids = append(ids, request.ID)
		}
	}
	return ids
}
