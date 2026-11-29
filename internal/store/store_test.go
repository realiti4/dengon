package store

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

var (
	claudeA = Party{Host: "claude", Session: "chat-a"}
	claudeB = Party{Host: "claude", Session: "chat-b"}
	codexR  = Party{Host: "codex", Session: "thread-r"}
	codexX  = Party{Host: "codex", Session: "thread-x"}
)

func open(t *testing.T, path string) *Store {
	t.Helper()
	s, err := Open(path)
	if err != nil {
		t.Fatalf("open %s: %v", path, err)
	}
	t.Cleanup(func() { s.Close() })
	return s
}

// The recovery sequence at the store level: the asker's process goes away, the
// reviewer answers meanwhile, and a new process for the same chat finds the
// answer without knowing the request id.
func TestAnswerStoredWhileAskerIsClosedIsFoundOnResume(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "folder with space", "dengon.db")

	asker := open(t, path)
	request, err := asker.CreateRequest(ctx, claudeA, codexR, "/project", "Is the plan sound?")
	if err != nil {
		t.Fatal(err)
	}
	asker.Close() // the asking chat is closed

	reviewer := open(t, path)
	if _, created, err := reviewer.StoreAnswer(ctx, request.ID, codexR, "Yes, with one change."); err != nil || !created {
		t.Fatalf("store answer: created=%v err=%v", created, err)
	}
	reviewer.Close()

	resumed := open(t, path)
	pending, err := resumed.Pending(ctx, claudeA)
	if err != nil {
		t.Fatal(err)
	}
	if len(pending) != 1 || pending[0].ID != request.ID {
		t.Fatalf("resumed chat: want its one request, got %+v", pending)
	}
	if pending[0].Answer == nil || pending[0].Answer.Body != "Yes, with one change." {
		t.Fatalf("resumed chat: want the exact answer, got %+v", pending[0].Answer)
	}
	if pending[0].Answer.From != codexR {
		t.Fatalf("answer attributed to %v, want %v", pending[0].Answer.From, codexR)
	}

	// A different chat in the same project gets nothing.
	other, err := resumed.Pending(ctx, claudeB)
	if err != nil {
		t.Fatal(err)
	}
	if len(other) != 0 {
		t.Fatalf("second chat: want nothing, got %+v", other)
	}

	// The store holds one request and one answer.
	requests, answers, err := resumed.Counts(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if requests != 1 || answers != 1 {
		t.Fatalf("store holds %d requests and %d answers, want 1 and 1", requests, answers)
	}
}

func TestShownAnswerLeavesPendingButStaysReadable(t *testing.T) {
	ctx := context.Background()
	s := open(t, filepath.Join(t.TempDir(), "dengon.db"))
	request, _ := s.CreateRequest(ctx, claudeA, codexR, "/project", "question")

	// Waiting requests are pending too, so the asker can see what is outstanding.
	pending, _ := s.Pending(ctx, claudeA)
	if len(pending) != 1 || pending[0].Answer != nil {
		t.Fatalf("before the answer: want one waiting request, got %+v", pending)
	}
	if err := s.MarkShown(ctx, request.ID, "test"); err == nil {
		t.Fatal("marking an unanswered request as shown should fail")
	}

	s.StoreAnswer(ctx, request.ID, codexR, "answer")
	if err := s.MarkShown(ctx, request.ID, "test"); err != nil {
		t.Fatal(err)
	}
	if err := s.MarkShown(ctx, request.ID, "test"); err != nil {
		t.Fatalf("marking shown twice should be harmless: %v", err)
	}
	pending, _ = s.Pending(ctx, claudeA)
	if len(pending) != 0 {
		t.Fatalf("after showing: want nothing pending, got %+v", pending)
	}
	got, err := s.Get(ctx, request.ID)
	if err != nil || got.Answer == nil || got.Answer.Body != "answer" || !got.Shown {
		t.Fatalf("shown answer must stay readable by id: %+v err=%v", got, err)
	}
}

func TestOnlyTheAddressedReviewerCanAnswer(t *testing.T) {
	ctx := context.Background()
	s := open(t, filepath.Join(t.TempDir(), "dengon.db"))
	request, _ := s.CreateRequest(ctx, claudeA, codexR, "/project", "question")

	for _, intruder := range []Party{codexX, claudeA, claudeB} {
		if _, _, err := s.StoreAnswer(ctx, request.ID, intruder, "not mine to answer"); !errors.Is(err, ErrNotReviewer) {
			t.Fatalf("answer from %v: want ErrNotReviewer, got %v", intruder, err)
		}
	}
	if _, _, err := s.StoreAnswer(ctx, "no-such-id", codexR, "x"); !errors.Is(err, ErrUnknownRequest) {
		t.Fatalf("unknown id: want ErrUnknownRequest, got %v", err)
	}
	if _, answers, _ := s.Counts(ctx); answers != 0 {
		t.Fatalf("rejected answers must not be stored, found %d", answers)
	}
}

func TestSecondAnswerReturnsTheFirst(t *testing.T) {
	ctx := context.Background()
	s := open(t, filepath.Join(t.TempDir(), "dengon.db"))
	request, _ := s.CreateRequest(ctx, claudeA, codexR, "/project", "question")

	first, created, err := s.StoreAnswer(ctx, request.ID, codexR, "first answer")
	if err != nil || !created {
		t.Fatalf("first answer: created=%v err=%v", created, err)
	}
	again, created, err := s.StoreAnswer(ctx, request.ID, codexR, "a different second answer")
	if err != nil || created {
		t.Fatalf("second answer: created=%v err=%v", created, err)
	}
	if again.ID != first.ID || again.Body != "first answer" {
		t.Fatalf("second call must return the first answer unchanged, got %+v", again)
	}
}

// Several processes answer the same request at the same moment. Exactly one
// answer is stored and every caller is told the same one.
func TestSimultaneousAnswersStoreOne(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "dengon.db")
	request, err := open(t, path).CreateRequest(ctx, claudeA, codexR, "/project", "question")
	if err != nil {
		t.Fatal(err)
	}

	const callers = 8
	var (
		wg      sync.WaitGroup
		mu      sync.Mutex
		created int
		ids     = map[string]bool{}
	)
	for i := 0; i < callers; i++ {
		s := open(t, path) // a separate handle stands in for a separate process
		wg.Add(1)
		go func() {
			defer wg.Done()
			answer, made, err := s.StoreAnswer(ctx, request.ID, codexR, "the answer")
			if err != nil {
				t.Errorf("simultaneous answer: %v", err)
				return
			}
			mu.Lock()
			defer mu.Unlock()
			ids[answer.ID] = true
			if made {
				created++
			}
		}()
	}
	wg.Wait()
	if created != 1 || len(ids) != 1 {
		t.Fatalf("want one stored answer seen by all, got %d created and %d distinct ids", created, len(ids))
	}
	if _, answers, _ := open(t, path).Counts(ctx); answers != 1 {
		t.Fatalf("store holds %d answers, want 1", answers)
	}
}

func TestRepairingLaterDoesNotRedirectAnOutstandingRequest(t *testing.T) {
	ctx := context.Background()
	s := open(t, filepath.Join(t.TempDir(), "dengon.db"))
	first, _ := s.CreateRequest(ctx, claudeA, codexR, "/project", "for the first reviewer")
	// The asker later works with a different reviewer.
	second, _ := s.CreateRequest(ctx, claudeA, codexX, "/project", "for the second reviewer")

	if _, _, err := s.StoreAnswer(ctx, first.ID, codexX, "wrong reviewer"); !errors.Is(err, ErrNotReviewer) {
		t.Fatalf("new reviewer answering the old request: want ErrNotReviewer, got %v", err)
	}
	if _, created, err := s.StoreAnswer(ctx, first.ID, codexR, "right reviewer"); err != nil || !created {
		t.Fatalf("original reviewer must still be able to answer: created=%v err=%v", created, err)
	}
	got, _ := s.Get(ctx, second.ID)
	if got.Reviewer != codexX || got.Answer != nil {
		t.Fatalf("second request disturbed: %+v", got)
	}
}

func TestIDsSortByTimeAndDoNotRepeat(t *testing.T) {
	early := NewID(time.UnixMilli(1_700_000_000_000))
	late := NewID(time.UnixMilli(1_700_000_000_001))
	if len(early) != 16 || !(early < late) {
		t.Fatalf("ids must be 16 characters and sort by time: %q %q", early, late)
	}
	seen := map[string]bool{}
	now := time.Now()
	for i := 0; i < 5000; i++ {
		id := NewID(now)
		if seen[id] {
			t.Fatalf("repeated id %q within one millisecond", id)
		}
		seen[id] = true
	}
}

func TestParseParty(t *testing.T) {
	if p, err := ParseParty(" codex:01a2-thread "); err != nil || p != (Party{Host: "codex", Session: "01a2-thread"}) {
		t.Fatalf("got %+v, %v", p, err)
	}
	for _, bad := range []string{"", "codex", "codex:", ":x", "gemini:x"} {
		if _, err := ParseParty(bad); err == nil {
			t.Errorf("ParseParty(%q) should fail", bad)
		}
	}
}

func TestGrantBuysExactlyOneRequest(t *testing.T) {
	ctx := context.Background()
	s := open(t, filepath.Join(t.TempDir(), "dengon.db"))

	if _, _, err := s.CreateGrantedRequest(ctx, "no-such-go-ahead", claudeA, codexR, "/project", "question", nil); !errors.Is(err, ErrNoGrant) {
		t.Fatalf("without a grant: want ErrNoGrant, got %v", err)
	}
	if requests, _, _ := s.Counts(ctx); requests != 0 {
		t.Fatalf("a refused request must leave nothing behind, found %d", requests)
	}

	grant, err := s.AddGrant(ctx, claudeA, "test")
	if err != nil {
		t.Fatal(err)
	}
	// A second go-ahead, given for something else, must stay untouched throughout.
	other, _ := s.AddGrant(ctx, claudeA, "test")
	first, created, err := s.CreateGrantedRequest(ctx, grant.ID, claudeA, codexR, "/project", "question", nil)
	if err != nil || !created || !first.Authorised {
		t.Fatalf("with a grant: created=%v err=%v %+v", created, err, first)
	}
	if n, _ := s.UnusedGrants(ctx, claudeA); n != 1 {
		t.Fatalf("exactly the named grant must be spent, %d left", n)
	}

	// Word for word the same, with the same go-ahead: the existing request comes back.
	again, created, err := s.CreateGrantedRequest(ctx, grant.ID, claudeA, codexR, "/project", "question", nil)
	if err != nil || created || again.ID != first.ID {
		t.Fatalf("repeat: want the first request back, got id=%q created=%v err=%v", again.ID, created, err)
	}
	// The same go-ahead buys nothing else.
	if _, _, err := s.CreateGrantedRequest(ctx, grant.ID, claudeA, codexR, "/project", "another question", nil); !errors.Is(err, ErrNoGrant) {
		t.Fatalf("different question: want ErrNoGrant, got %v", err)
	}
	if _, _, err := s.CreateGrantedRequest(ctx, grant.ID, claudeA, codexX, "/project", "question", nil); !errors.Is(err, ErrNoGrant) {
		t.Fatalf("different reviewer: want ErrNoGrant, got %v", err)
	}
	if requests, _, _ := s.Counts(ctx); requests != 1 {
		t.Fatalf("store holds %d requests, want 1", requests)
	}
	// The other go-ahead was never touched, and still buys its own request.
	if n, _ := s.UnusedGrants(ctx, claudeA); n != 1 {
		t.Fatalf("the other go-ahead must still be unused, %d left", n)
	}
	if second, created, err := s.CreateGrantedRequest(ctx, other.ID, claudeA, codexR, "/project", "another question", nil); err != nil || !created || second.ID == first.ID {
		t.Fatalf("the other go-ahead buys its own request: %+v %v %v", second, created, err)
	}
}

func TestGrantBelongsToOneChatAndExpires(t *testing.T) {
	ctx := context.Background()
	s := open(t, filepath.Join(t.TempDir(), "dengon.db"))
	clock := time.Now()
	s.now = func() time.Time { return clock }

	grant, _ := s.AddGrant(ctx, claudeA, "test")
	if _, _, err := s.CreateGrantedRequest(ctx, grant.ID, claudeB, codexR, "/project", "question", nil); !errors.Is(err, ErrNoGrant) {
		t.Fatalf("another chat must not spend this chat's grant, even knowing its code, got %v", err)
	}
	if n, _ := s.UnusedGrants(ctx, claudeA); n != 1 {
		t.Fatalf("the grant must still be there for its own chat, %d left", n)
	}

	clock = clock.Add(GrantLifetime + time.Second)
	if n, _ := s.UnusedGrants(ctx, claudeA); n != 0 {
		t.Fatalf("an old grant must not count, %d reported", n)
	}
	if _, _, err := s.CreateGrantedRequest(ctx, grant.ID, claudeA, codexR, "/project", "question", nil); !errors.Is(err, ErrNoGrant) {
		t.Fatalf("an expired grant must not buy a review, got %v", err)
	}
}

// Several asks arrive at the same moment on a single grant, from separate
// processes. Exactly one review is created.
func TestSimultaneousAsksOnOneGrantCreateOneReview(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "dengon.db")
	grant, err := open(t, path).AddGrant(ctx, claudeA, "test")
	if err != nil {
		t.Fatal(err)
	}

	const callers = 8
	var (
		wg      sync.WaitGroup
		mu      sync.Mutex
		created int
		ids     = map[string]bool{}
	)
	for i := 0; i < callers; i++ {
		s := open(t, path)
		wg.Add(1)
		go func() {
			defer wg.Done()
			request, made, err := s.CreateGrantedRequest(ctx, grant.ID, claudeA, codexR, "/project", "the one question", nil)
			if err != nil {
				t.Errorf("simultaneous ask: %v", err)
				return
			}
			mu.Lock()
			defer mu.Unlock()
			ids[request.ID] = true
			if made {
				created++
			}
		}()
	}
	wg.Wait()
	if created != 1 || len(ids) != 1 {
		t.Fatalf("want one review that every caller is told about, got %d created and %d distinct ids", created, len(ids))
	}
	if requests, _, _ := open(t, path).Counts(ctx); requests != 1 {
		t.Fatalf("store holds %d requests, want 1", requests)
	}
}

// The "same request again" rule must not revive an old
// request, nor one about different files.
func TestARepeatedRequestIsOnlyTheSameWhileFreshAndAboutTheSameFiles(t *testing.T) {
	ctx := context.Background()
	s := open(t, filepath.Join(t.TempDir(), "dengon.db"))
	clock := time.Now()
	s.now = func() time.Time { return clock }
	plan := []File{{Path: "/project/PLAN.md", SHA256: "aaaa"}}

	grant, _ := s.AddGrant(ctx, claudeA, "test")
	first, _, err := s.CreateGrantedRequest(ctx, grant.ID, claudeA, codexR, "/project", "review this plan", plan)
	if err != nil {
		t.Fatal(err)
	}
	if got, _ := s.Get(ctx, first.ID); len(got.Files) != 1 || got.Files[0] != plan[0] {
		t.Fatalf("the files under review must be stored with the request: %+v", got.Files)
	}

	// The same words about the same revision, a moment later: the same request.
	if again, created, err := s.CreateGrantedRequest(ctx, grant.ID, claudeA, codexR, "/project", "review this plan", plan); err != nil || created || again.ID != first.ID {
		t.Fatalf("a prompt repeat must return the first request: %q %v %v", again.ID, created, err)
	}
	// The same words about a changed file, or about no file, are another review.
	changed := []File{{Path: "/project/PLAN.md", SHA256: "bbbb"}}
	for _, files := range [][]File{changed, nil} {
		if _, _, err := s.CreateGrantedRequest(ctx, grant.ID, claudeA, codexR, "/project", "review this plan", files); !errors.Is(err, ErrNoGrant) {
			t.Fatalf("different files %v: want ErrNoGrant, got %v", files, err)
		}
		// Asked plainly, they are a new request too, not the old one found again.
		if plain, created, err := s.CreatePlainRequest(ctx, claudeA, codexR, "/project", "review this plan", files, OnReplyWake); err != nil || !created || plain.ID == first.ID {
			t.Fatalf("different files %v asked plainly: want a new request, got %+v %v %v", files, plain, created, err)
		}
	}
	// The next day the same words do not bring the old request back, with the
	// go-ahead's code or without it.
	clock = clock.Add(24 * time.Hour)
	if _, _, err := s.CreateGrantedRequest(ctx, grant.ID, claudeA, codexR, "/project", "review this plan", plan); !errors.Is(err, ErrNoGrant) {
		t.Fatalf("an old request must not be revived: want ErrNoGrant, got %v", err)
	}
	if plain, created, err := s.CreatePlainRequest(ctx, claudeA, codexR, "/project", "review this plan", plan, OnReplyWake); err != nil || !created || plain.ID == first.ID {
		t.Fatalf("an old request must not be found again by a plain ask: %+v %v %v", plain, created, err)
	}
}

func TestASendIsClaimedOnceAndARefusalReleasesIt(t *testing.T) {
	ctx := context.Background()
	s := open(t, filepath.Join(t.TempDir(), "dengon.db"))
	request, _ := s.CreateRequest(ctx, claudeA, codexR, "/project", "question")
	claim := func() bool {
		ok, err := s.ClaimSubmission(ctx, request.ID)
		if err != nil {
			t.Fatal(err)
		}
		return ok
	}
	if !claim() || claim() {
		t.Fatal("a send can be claimed once while its outcome is open")
	}
	if got, _ := s.Get(ctx, request.ID); got.SendState != "submitting" || got.Queued {
		t.Fatalf("an open send reads as started, not as queued: %+v", got)
	}
	s.AddReceipt(ctx, request.ID, "submit_failed", "codex refused")
	if !claim() {
		t.Fatal("a certain refusal must release the claim")
	}
	s.AddReceipt(ctx, request.ID, "submitted", "accepted")
	if claim() {
		t.Fatal("an accepted send must never be claimed again")
	}
	if got, _ := s.Get(ctx, request.ID); got.SendState != "submitted" || !got.Queued {
		t.Fatalf("an accepted send reads as queued: %+v", got)
	}
}

// A store written by an earlier version is brought up to date when it is
// opened, and nothing in it is lost.
func TestAnOlderStoreIsUpdatedWhenOpened(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "dengon.db")
	s := open(t, path)
	// Put the presence table back to the shape it had before the computer name was recorded.
	for _, statement := range []string{
		`DROP TABLE presence`,
		`CREATE TABLE presence (host TEXT NOT NULL, session TEXT NOT NULL, project TEXT NOT NULL,
		   first_seen_ms INTEGER NOT NULL, last_seen_ms INTEGER NOT NULL, last_event TEXT NOT NULL,
		   PRIMARY KEY (host, session))`,
		`INSERT INTO presence VALUES ('codex', 'thread-old', '/project', 1, 2, 'Stop')`,
	} {
		if _, err := s.Exec(ctx, statement); err != nil {
			t.Fatal(err)
		}
	}
	s.Close()

	// Two processes open the old store at the same moment.
	var wg sync.WaitGroup
	for i := 0; i < 2; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			opened, err := Open(path)
			if err != nil {
				t.Errorf("opening an older store: %v", err)
				return
			}
			opened.Close()
		}()
	}
	wg.Wait()

	updated := open(t, path)
	old, ok, err := updated.LastSeen(ctx, Party{Host: "codex", Session: "thread-old"})
	if err != nil || !ok || old.Project != "/project" || old.Machine != "" {
		t.Fatalf("a chat recorded by the earlier version must still be there, with no computer name yet: %+v %v %v", old, ok, err)
	}
	if err := updated.Touch(ctx, codexR, "/project", "desk-1", "Stop"); err != nil {
		t.Fatal(err)
	}
	if seen, _, _ := updated.LastSeen(ctx, codexR); seen.Machine != "desk-1" {
		t.Fatalf("the computer name must be recorded from now on: %+v", seen)
	}
}

func TestAHeldRequestNeedsNoGoAheadAndIsLimited(t *testing.T) {
	ctx := context.Background()
	s := open(t, filepath.Join(t.TempDir(), "dengon.db"))

	held, created, err := s.CreatePlainRequest(ctx, claudeA, codexR, "/project", "held question", nil, OnReplyHold)
	if err != nil || !created || !held.Held {
		t.Fatalf("a held request needs no go-ahead: %+v %v %v", held, created, err)
	}
	if got, _ := s.Get(ctx, held.ID); !got.Held {
		t.Fatalf("the stored request is held: %+v", got)
	}
	// The same question again is the same request, and does not count twice.
	if again, created, err := s.CreatePlainRequest(ctx, claudeA, codexR, "/project", "held question", nil, OnReplyHold); err != nil || created || again.ID != held.ID {
		t.Fatalf("a repeat must return the earlier request: %+v %v %v", again, created, err)
	}
	// The same words asked again, this time to be told: still the same
	// question. What is to happen on the answer does not make it another one.
	if again, created, err := s.CreatePlainRequest(ctx, claudeA, codexR, "/project", "held question", nil, OnReplyWake); err != nil || created || again.ID != held.ID {
		t.Fatalf("the same question asked to wake must return the held request: %+v %v %v", again, created, err)
	}
	// A request made with the user's go-ahead is always its own request: the
	// user ran the command to send it.
	grant, _ := s.AddGrant(ctx, claudeA, "test")
	woken, _, err := s.CreateGrantedRequest(ctx, grant.ID, claudeA, codexR, "/project", "with the command", nil)
	if err != nil || woken.ID == held.ID {
		t.Fatalf("a request made with a go-ahead is its own request: %+v %v", woken, err)
	}
	if got, _ := s.Get(ctx, woken.ID); got.Held {
		t.Fatalf("a request paid for by a go-ahead wakes the chat: %+v", got)
	}
	// A plain ask with the words of that request, while it is outstanding, is
	// a retry of it and not a new one.
	if again, created, err := s.CreatePlainRequest(ctx, claudeA, codexR, "/project", "with the command", nil, OnReplyHold); err != nil || created || again.ID != woken.ID {
		t.Fatalf("a plain repeat of a backed request must return it: %+v %v %v", again, created, err)
	}

	for n := 2; n <= PlainLimit; n++ {
		if _, _, err := s.CreatePlainRequest(ctx, claudeA, codexR, "/project", fmt.Sprintf("held question %d", n), nil, OnReplyHold); err != nil {
			t.Fatalf("request %d of %d must be allowed: %v", n, PlainLimit, err)
		}
	}
	if _, _, err := s.CreatePlainRequest(ctx, claudeA, codexR, "/project", "one too many", nil, OnReplyHold); !errors.Is(err, ErrTooManyPlain) {
		t.Fatalf("past the limit the request is refused, got %v", err)
	}
	if requests, _, _ := s.Counts(ctx); requests != PlainLimit+1 {
		t.Fatalf("a refused request leaves nothing behind: %d requests, want %d", requests, PlainLimit+1)
	}
	// The limit is per chat, and it passes with time.
	if _, _, err := s.CreatePlainRequest(ctx, Party{Host: "claude", Session: "chat-c"}, codexR, "/project", "another chat", nil, OnReplyHold); err != nil {
		t.Fatalf("another chat has its own limit: %v", err)
	}
	s.now = func() time.Time { return time.Now().Add(PlainWindow + time.Minute) }
	if _, _, err := s.CreatePlainRequest(ctx, claudeA, codexR, "/project", "later", nil, OnReplyHold); err != nil {
		t.Fatalf("after the window the chat may ask again: %v", err)
	}
}

func TestRequestsFromAnOlderStoreKeepTheirOrdinaryBehaviour(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "dengon.db")
	s := open(t, path)
	// The messages table as the earlier version made it, with one request in it.
	for _, statement := range []string{
		`ALTER TABLE messages DROP COLUMN on_reply`,
		`ALTER TABLE messages DROP COLUMN to_folder`,
		`INSERT INTO messages (id, kind, from_host, from_session, to_host, to_session, project, body, created_ms)
		 VALUES ('old-request-0001', 'ask', 'claude', 'chat-a', 'codex', 'thread-r', '/project', 'an older question', 1)`,
	} {
		if _, err := s.Exec(ctx, statement); err != nil {
			t.Fatal(err)
		}
	}
	s.Close()

	updated := open(t, path)
	if got, err := updated.Get(ctx, "old-request-0001"); err != nil || got.Held || got.Folder != "" || got.Withdrawn {
		t.Fatalf("a request from the earlier version is an ordinary one: %+v %v", got, err)
	}
	if waiting, _, err := updated.CreatePlainRequest(ctx, claudeA, FolderParty("/work/forecast"), "/project", "a question for a folder", nil, OnReplyWake); err != nil || waiting.Folder != "/work/forecast" {
		t.Fatalf("the updated store must take requests addressed to a folder: %+v %v", waiting, err)
	}
	if held, _, err := updated.CreatePlainRequest(ctx, claudeA, codexR, "/project", "a new held question", nil, OnReplyHold); err != nil || !held.Held {
		t.Fatalf("the updated store must take held requests: %+v %v", held, err)
	}
}

// A go-ahead is spent only by the request that names it. A plain request made
// while one is waiting leaves it alone, whatever is to happen on its answer,
// is not recorded as authorised, and counts toward the limit.
func TestAPlainRequestNeverSpendsAWaitingGoAhead(t *testing.T) {
	ctx := context.Background()
	s := open(t, filepath.Join(t.TempDir(), "dengon.db"))

	grant, _ := s.AddGrant(ctx, claudeA, "test")
	for _, wake := range []bool{true, false} {
		plain, created, err := s.CreatePlainRequest(ctx, claudeA, codexR, "/project", fmt.Sprintf("question %v", wake), nil, map[bool]string{true: OnReplyWake, false: OnReplyHold}[wake])
		if err != nil || !created {
			t.Fatal(err)
		}
		if got, _ := s.Get(ctx, plain.ID); got.Authorised {
			t.Fatalf("a plain request must not be recorded as authorised: %+v", got)
		}
	}
	if n, _ := s.UnusedGrants(ctx, claudeA); n != 1 {
		t.Fatalf("the waiting go-ahead must be untouched, %d left", n)
	}
	backed, created, err := s.CreateGrantedRequest(ctx, grant.ID, claudeA, codexR, "/project", "the command's question", nil)
	if err != nil || !created {
		t.Fatalf("the go-ahead still buys the request it was given for: %v %v", created, err)
	}
	if got, _ := s.Get(ctx, backed.ID); !got.Authorised {
		t.Fatalf("that request is the authorised one: %+v", got)
	}
}

// A request can ask to wake the chat without a go-ahead. It is then a plain
// request like a held one: not marked as authorised, and counted toward the
// same limit. And a held request can be changed into a waking one afterwards,
// by the chat that asked and by nobody else.
func TestAPlainRequestCanWakeAndAHeldOneCanBeChangedLater(t *testing.T) {
	ctx := context.Background()
	s := open(t, filepath.Join(t.TempDir(), "dengon.db"))

	waking, created, err := s.CreatePlainRequest(ctx, claudeA, codexR, "/project", "tell me", nil, OnReplyWake)
	if err != nil || !created || waking.Held {
		t.Fatalf("a plain request may wake: %+v %v %v", waking, created, err)
	}
	if got, _ := s.Get(ctx, waking.ID); got.Held || got.Authorised {
		t.Fatalf("stored as waking and not authorised: %+v", got)
	}
	grant, _ := s.AddGrant(ctx, claudeA, "test")
	backed, _, _ := s.CreateGrantedRequest(ctx, grant.ID, claudeA, codexR, "/project", "with the command", nil)
	if got, _ := s.Get(ctx, backed.ID); got.Held || !got.Authorised || !backed.Authorised {
		t.Fatalf("a request paid for by a go-ahead is authorised: %+v", got)
	}

	held, _, _ := s.CreatePlainRequest(ctx, claudeA, codexR, "/project", "held first", nil, OnReplyHold)
	// Only the chat that asked can change it, and an unknown id changes nothing.
	for _, try := range []struct {
		id string
		by Party
	}{{held.ID, claudeB}, {held.ID, codexR}, {"no-such-request-1", claudeA}} {
		if changed, err := s.RequestNotify(ctx, try.id, try.by); err != nil || changed {
			t.Fatalf("%v must not be able to change %s: %v %v", try.by, try.id, changed, err)
		}
	}
	if got, _ := s.Get(ctx, held.ID); !got.Held {
		t.Fatalf("the request must still be held: %+v", got)
	}
	if changed, err := s.RequestNotify(ctx, held.ID, claudeA); err != nil || !changed {
		t.Fatalf("the asking chat changes its held request: %v %v", changed, err)
	}
	if got, _ := s.Get(ctx, held.ID); got.Held || got.Authorised {
		t.Fatalf("after the change it wakes, and is still a plain request: %+v", got)
	}
	// Asking twice changes nothing more, and no request was added by any of it.
	if changed, err := s.RequestNotify(ctx, held.ID, claudeA); err != nil || changed {
		t.Fatalf("a second change is no change: %v %v", changed, err)
	}
	if requests, _, _ := s.Counts(ctx); requests != 3 {
		t.Fatalf("changing a request adds none, found %d", requests)
	}

	// The plain ones count toward one limit whatever happens on their answer;
	// the backed one does not count.
	for n := 3; n <= PlainLimit; n++ {
		if _, _, err := s.CreatePlainRequest(ctx, claudeA, codexR, "/project", fmt.Sprintf("plain request %d", n), nil, OnReplyWake); err != nil {
			t.Fatalf("plain request %d of %d is within the limit: %v", n, PlainLimit, err)
		}
	}
	if _, _, err := s.CreatePlainRequest(ctx, claudeA, codexR, "/project", "one too many", nil, OnReplyWake); !errors.Is(err, ErrTooManyPlain) {
		t.Fatalf("a waking plain request past the limit is refused, got %v", err)
	}
	if _, _, err := s.CreatePlainRequest(ctx, claudeA, codexR, "/project", "one too many, held", nil, OnReplyHold); !errors.Is(err, ErrTooManyPlain) {
		t.Fatalf("a held plain request past the limit is refused, got %v", err)
	}
}

func TestANamePointsToOneChatAndCanBeMoved(t *testing.T) {
	ctx := context.Background()
	s := open(t, filepath.Join(t.TempDir(), "dengon.db"))

	if _, known, err := s.Named(ctx, "Frontend"); err != nil || known {
		t.Fatalf("an unknown name: %v %v", known, err)
	}
	for _, bad := range []string{"", "has:colon", "two\nlines", strings.Repeat("x", 41)} {
		if _, _, err := s.SetName(ctx, bad, claudeB); err == nil {
			t.Fatalf("%q must not be accepted as a name", bad)
		}
	}
	if _, moved, err := s.SetName(ctx, "Frontend", claudeB); err != nil || moved {
		t.Fatalf("a new name is not a move: %v %v", moved, err)
	}
	// Found whatever the case, and setting it again for the same chat is no move.
	if chat, known, _ := s.Named(ctx, "frontend"); !known || chat != claudeB {
		t.Fatalf("a name is found whatever its case: %v %v", chat, known)
	}
	if _, moved, _ := s.SetName(ctx, "FRONTEND", claudeB); moved {
		t.Fatal("naming the same chat again is not a move")
	}
	if names, _ := s.NamesOf(ctx, claudeB); len(names) != 1 {
		t.Fatalf("one name, whatever the spelling: %v", names)
	}
	// Given to another chat, it moves, and the earlier holder is reported.
	if previous, moved, err := s.SetName(ctx, "Frontend", claudeA); err != nil || !moved || previous != claudeB {
		t.Fatalf("a move reports who held the name: %v %v %v", previous, moved, err)
	}
	if chat, _, _ := s.Named(ctx, "Frontend"); chat != claudeA {
		t.Fatalf("after the move the name leads to the new chat: %v", chat)
	}
	if names, _ := s.NamesOf(ctx, claudeB); len(names) != 0 {
		t.Fatalf("the earlier holder has lost the name: %v", names)
	}
}

func TestANoteIsNotAQuestionAndEndsWhenDelivered(t *testing.T) {
	ctx := context.Background()
	s := open(t, filepath.Join(t.TempDir(), "dengon.db"))
	if _, _, err := s.CreatePlainRequest(ctx, claudeA, claudeB, "/project", "x", nil, "sideways"); err == nil {
		t.Fatal("an unknown on_reply must be refused")
	}

	note, _, err := s.CreatePlainRequest(ctx, claudeA, claudeB, "/project", "v0.7 is out", nil, OnReplyNone)
	if err != nil || !note.Note || !note.Held {
		t.Fatalf("a note expects nothing and wakes nobody: %+v %v", note, err)
	}
	if got, _ := s.Get(ctx, note.ID); !got.Note || !got.Held {
		t.Fatalf("stored as a note: %+v", got)
	}
	// The same words again before delivery are the same note; as a question they are a new request.
	if again, created, _ := s.CreatePlainRequest(ctx, claudeA, claudeB, "/project", "v0.7 is out", nil, OnReplyNone); created || again.ID != note.ID {
		t.Fatalf("a repeated note before delivery is the same note: %+v %v", again, created)
	}
	question, created, _ := s.CreatePlainRequest(ctx, claudeA, claudeB, "/project", "v0.7 is out", nil, OnReplyHold)
	if !created || question.ID == note.ID || question.Note {
		t.Fatalf("a question with the words of a note is its own request: %+v %v", question, created)
	}
	// A note cannot be turned into something that waits for an answer.
	if changed, _ := s.RequestNotify(ctx, note.ID, claudeA); changed {
		t.Fatal("a note has no answer to be told about")
	}

	// Handed to the route and posted: the note is finished for its sender.
	s.AddReceipt(ctx, note.ID, "submitted", "store")
	if pending, _ := s.Pending(ctx, claudeA); len(pending) != 2 {
		t.Fatalf("before delivery both are on their way, found %d", len(pending))
	}
	s.AddReceipt(ctx, note.ID, "presented", "inbox")
	pending, _ := s.Pending(ctx, claudeA)
	if len(pending) != 1 || pending[0].ID != question.ID {
		t.Fatalf("a delivered note no longer waits; the question does: %+v", pending)
	}
	// And the same words sent as a note again are a new note.
	if again, created, _ := s.CreatePlainRequest(ctx, claudeA, claudeB, "/project", "v0.7 is out", nil, OnReplyNone); !created || again.ID == note.ID {
		t.Fatalf("a note sent again after delivery is sent again: %+v %v", again, created)
	}
}

func TestARequestIsPostedIntoAChatAtMostOnceByItself(t *testing.T) {
	ctx := context.Background()
	s := open(t, filepath.Join(t.TempDir(), "dengon.db"))
	request, _, _ := s.CreatePlainRequest(ctx, claudeA, claudeB, "/project", "do the work", nil, OnReplyHold)

	// Not yet handed to the route: nothing to post.
	if waiting, _ := s.AwaitingPresentation(ctx, claudeB); len(waiting) != 0 {
		t.Fatalf("a request that was not handed over is not posted: %d", len(waiting))
	}
	s.AddReceipt(ctx, request.ID, "submitted", "store")
	if waiting, _ := s.AwaitingPresentation(ctx, claudeB); len(waiting) != 1 {
		t.Fatalf("handed over and not yet posted: %d", len(waiting))
	}
	if waiting, _ := s.AwaitingPresentation(ctx, claudeA); len(waiting) != 0 {
		t.Fatalf("only the chat it is addressed to posts it: %d", len(waiting))
	}
	if first, _ := s.ClaimPresenting(ctx, request.ID); !first {
		t.Fatal("the first claim must succeed")
	}
	// The outcome was never recorded: it is not claimable again, however long ago.
	s.now = func() time.Time { return time.Now().Add(24 * time.Hour) }
	if again, _ := s.ClaimPresenting(ctx, request.ID); again {
		t.Fatal("a post with an unknown outcome must not be claimed again")
	}
	if waiting, _ := s.AwaitingPresentation(ctx, claudeB); len(waiting) != 0 {
		t.Fatalf("nor offered for posting again: %d", len(waiting))
	}
	if got, _ := s.Get(ctx, request.ID); got.PresentState != "presenting" || got.Presented {
		t.Fatalf("the sender sees an unknown outcome: %+v", got)
	}
	// A failure for certain releases it; a success ends it.
	s.AddReceipt(ctx, request.ID, "present_failed", "the chat is closed")
	if waiting, _ := s.AwaitingPresentation(ctx, claudeB); len(waiting) != 1 {
		t.Fatalf("a post that failed for certain is offered again: %d", len(waiting))
	}
	if again, _ := s.ClaimPresenting(ctx, request.ID); !again {
		t.Fatal("after a certain failure the request can be claimed again")
	}
	s.AddReceipt(ctx, request.ID, "presented", "inbox")
	if again, _ := s.ClaimPresenting(ctx, request.ID); again {
		t.Fatal("a posted request must not be claimed again")
	}
	if got, _ := s.Get(ctx, request.ID); !got.Presented {
		t.Fatalf("posted: %+v", got)
	}
}

func TestChatsAreSeenAcrossProjects(t *testing.T) {
	ctx := context.Background()
	s := open(t, filepath.Join(t.TempDir(), "dengon.db"))
	s.Touch(ctx, claudeA, "/work/backend", "desk-1", "running")
	s.Touch(ctx, claudeB, "/work/frontend", "desk-1", "running")
	s.Touch(ctx, codexR, "/work/frontend", "desk-1", "Stop")
	since := time.Now().Add(-time.Hour)
	if all, _ := s.Seen(ctx, "claude", "", since); len(all) != 2 {
		t.Fatalf("every Claude chat on the computer, found %d", len(all))
	}
	if one, _ := s.Seen(ctx, "claude", "/work/frontend", since); len(one) != 1 || one[0].Party != claudeB {
		t.Fatalf("one project's Claude chats: %+v", one)
	}
	if codex, _ := s.Seen(ctx, "codex", "/work/frontend", since); len(codex) != 1 {
		t.Fatalf("Codex chats are listed by project as before: %+v", codex)
	}
}

// Handing a request to the local route is one step, and doing it again
// changes nothing: a retry can never queue a request twice.
func TestMarkingARequestQueuedIsDoneOnce(t *testing.T) {
	ctx := context.Background()
	s := open(t, filepath.Join(t.TempDir(), "dengon.db"))
	request, _, _ := s.CreatePlainRequest(ctx, claudeA, claudeB, "/project", "do the work", nil, OnReplyHold)
	// An earlier attempt claimed the send and never finished it.
	s.ClaimSubmission(ctx, request.ID)
	for i := 0; i < 3; i++ {
		if err := s.MarkQueued(ctx, request.ID, "store"); err != nil {
			t.Fatal(err)
		}
	}
	if got, _ := s.Get(ctx, request.ID); !got.Queued || got.SendState != "submitted" {
		t.Fatalf("the request is queued, whatever came before: %+v", got)
	}
	var marks int
	rows, err := s.db.QueryContext(ctx, `SELECT COUNT(*) FROM receipts WHERE message_id = ? AND state = 'submitted'`, request.ID)
	if err != nil {
		t.Fatal(err)
	}
	for rows.Next() {
		rows.Scan(&marks)
	}
	rows.Close()
	if marks != 1 {
		t.Fatalf("queued once, recorded once: found %d records", marks)
	}
	if waiting, _ := s.AwaitingPresentation(ctx, claudeB); len(waiting) != 1 {
		t.Fatalf("and it is offered for posting once: %d", len(waiting))
	}
}

// A request can be addressed to a project folder. It waits there, held by no
// chat, until one chat working in that folder takes it. From then on it is
// that chat's: addressed to it, answered by it alone, and never posted into
// it a second time. Another chat of the folder can take it over when that is
// said, and the first can then no longer answer.
func TestARequestForAFolderWaitsUntilOneChatTakesIt(t *testing.T) {
	ctx := context.Background()
	s := open(t, filepath.Join(t.TempDir(), "dengon.db"))
	folder := "/work/forecast"
	request, created, err := s.CreatePlainRequest(ctx, claudeA, FolderParty(folder), "/work/shop", "Run the backtest.", nil, OnReplyWake)
	if err != nil || !created || request.Folder != folder || request.Reviewer != FolderParty(folder) {
		t.Fatalf("a request for a folder: %+v %v %v", request, created, err)
	}
	// Until it is handed over it is not on offer, like any other request.
	if waiting, _ := s.WaitingFor(ctx, folder); len(waiting) != 0 {
		t.Fatalf("a request that was not handed over must not be offered: %+v", waiting)
	}
	if err := s.MarkQueued(ctx, request.ID, "store: waits for a chat in the folder"); err != nil {
		t.Fatal(err)
	}
	if waiting, _ := s.WaitingFor(ctx, folder); len(waiting) != 1 || waiting[0].ID != request.ID {
		t.Fatalf("the request waits for its folder: %+v", waiting)
	}
	if elsewhere, _ := s.WaitingFor(ctx, "/work/other"); len(elsewhere) != 0 {
		t.Fatalf("it waits for that folder and no other: %+v", elsewhere)
	}
	// Nobody holds it yet, so nobody can answer it.
	if _, _, err := s.StoreAnswer(ctx, request.ID, claudeB, "Done."); !errors.Is(err, ErrNotReviewer) {
		t.Fatalf("a chat that has not taken the request cannot answer it: %v", err)
	}

	taker, other := Party{Host: "claude", Session: "chat-forecast"}, Party{Host: "claude", Session: "chat-forecast-2"}
	if previous, err := s.Take(ctx, request.ID, taker, false); err != nil || previous != FolderParty(folder) {
		t.Fatalf("the first chat takes it from the folder: %v %v", previous, err)
	}
	got, _ := s.Get(ctx, request.ID)
	if got.Reviewer != taker || got.Folder != folder || !got.Presented {
		t.Fatalf("taken, it is that chat's, keeps its folder, and counts as having entered the chat: %+v", got)
	}
	if waiting, _ := s.WaitingFor(ctx, folder); len(waiting) != 0 {
		t.Fatalf("a taken request no longer waits: %+v", waiting)
	}
	if held, _ := s.TakenIn(ctx, folder); len(held) != 1 || held[0].Reviewer != taker {
		t.Fatalf("it is listed as taken in that folder: %+v", held)
	}
	if post, _ := s.AwaitingPresentation(ctx, taker); len(post) != 0 {
		t.Fatalf("a request a chat took itself must not be posted into it as well: %+v", post)
	}
	if again, err := s.Take(ctx, request.ID, taker, false); err != nil || again != taker {
		t.Fatalf("taking what the chat already holds changes nothing: %v %v", again, err)
	}

	// Another chat of the folder gets it only by saying it takes it over.
	if holder, err := s.Take(ctx, request.ID, other, false); !errors.Is(err, ErrHeldByAnother) || holder != taker {
		t.Fatalf("a held request is not taken by accident: %v %v", holder, err)
	}
	if previous, err := s.Take(ctx, request.ID, other, true); err != nil || previous != taker {
		t.Fatalf("taking over moves it from the chat that held it: %v %v", previous, err)
	}
	if _, _, err := s.StoreAnswer(ctx, request.ID, taker, "Too late."); !errors.Is(err, ErrNotReviewer) {
		t.Fatalf("the chat it was taken from can no longer answer: %v", err)
	}
	if _, created, err := s.StoreAnswer(ctx, request.ID, other, "Backtest done."); err != nil || !created {
		t.Fatalf("the chat that holds it answers: %v %v", created, err)
	}
	if _, err := s.Take(ctx, request.ID, taker, true); !errors.Is(err, ErrAnswered) {
		t.Fatalf("an answered request is finished: %v", err)
	}
	if held, _ := s.TakenIn(ctx, folder); len(held) != 0 {
		t.Fatalf("an answered request is no longer listed as taken: %+v", held)
	}
	var steps []string
	receipts, _ := s.Receipts(ctx, request.ID)
	for _, receipt := range receipts {
		if receipt.State == "taken" {
			steps = append(steps, receipt.Detail)
		}
	}
	if len(steps) != 2 || steps[0] != "by claude:chat-forecast" || steps[1] != "by claude:chat-forecast-2, from claude:chat-forecast" {
		t.Fatalf("each change of hands is recorded: %q", steps)
	}

	// A request sent to a chat has its chat and cannot be taken.
	direct, _ := s.CreateRequest(ctx, claudeA, claudeB, "/work/shop", "For one chat.")
	if _, err := s.Take(ctx, direct.ID, other, true); !errors.Is(err, ErrNotForFolder) {
		t.Fatalf("a request addressed to a chat is not up for taking: %v", err)
	}
}

// Two chats that take the same request at the same moment: one gets it, and
// the other is told who did.
func TestOnlyOneChatTakesARequestForAFolder(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "dengon.db")
	sender := open(t, path)
	request, _, err := sender.CreatePlainRequest(ctx, claudeA, FolderParty("/work/forecast"), "/work/shop", "Run the backtest.", nil, OnReplyWake)
	if err != nil {
		t.Fatal(err)
	}
	sender.MarkQueued(ctx, request.ID, "")
	const chats = 6
	var (
		wg      sync.WaitGroup
		mu      sync.Mutex
		winners []Party
		told    []Party
	)
	for i := 0; i < chats; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			own, err := Open(path) // each chat's server is a process of its own
			if err != nil {
				t.Errorf("open: %v", err)
				return
			}
			defer own.Close()
			me := Party{Host: "claude", Session: fmt.Sprintf("chat-%d", i)}
			previous, err := own.Take(ctx, request.ID, me, false)
			mu.Lock()
			defer mu.Unlock()
			switch {
			case err == nil:
				winners = append(winners, me)
			case errors.Is(err, ErrHeldByAnother):
				told = append(told, previous)
			default:
				t.Errorf("take: %v", err)
			}
		}(i)
	}
	wg.Wait()
	if len(winners) != 1 || len(told) != chats-1 {
		t.Fatalf("exactly one chat takes it: %d took it, %d were refused", len(winners), len(told))
	}
	for _, holder := range told {
		if holder != winners[0] {
			t.Fatalf("a chat that lost is told who holds it: told %v, held by %v", holder, winners[0])
		}
	}
	if receipts, _ := sender.Receipts(ctx, request.ID); countState(receipts, "taken") != 1 {
		t.Fatalf("one taking is recorded: %+v", receipts)
	}
}

func countState(receipts []Receipt, state string) int {
	n := 0
	for _, receipt := range receipts {
		if receipt.State == state {
			n++
		}
	}
	return n
}

// The chat that sent a request for a folder can take it back while it waits.
// Once a chat works on it, it cannot: taking it away would not stop the work.
func TestARequestThatWaitsForAFolderCanBeWithdrawn(t *testing.T) {
	ctx := context.Background()
	s := open(t, filepath.Join(t.TempDir(), "dengon.db"))
	folder := "/work/forecast"
	request, _, _ := s.CreatePlainRequest(ctx, claudeA, FolderParty(folder), "/work/shop", "Run the backtest.", nil, OnReplyWake)
	s.MarkQueued(ctx, request.ID, "")

	if err := s.Withdraw(ctx, request.ID, claudeB); !errors.Is(err, ErrNotAsker) {
		t.Fatalf("only the chat that sent it can withdraw it: %v", err)
	}
	if err := s.Withdraw(ctx, request.ID, claudeA); err != nil {
		t.Fatalf("withdraw: %v", err)
	}
	if err := s.Withdraw(ctx, request.ID, claudeA); err != nil {
		t.Fatalf("withdrawing twice changes nothing: %v", err)
	}
	if got, _ := s.Get(ctx, request.ID); !got.Withdrawn {
		t.Fatalf("it is marked as withdrawn: %+v", got)
	}
	if waiting, _ := s.WaitingFor(ctx, folder); len(waiting) != 0 {
		t.Fatalf("a withdrawn request is not offered: %+v", waiting)
	}
	if _, err := s.Take(ctx, request.ID, claudeB, true); !errors.Is(err, ErrWithdrawn) {
		t.Fatalf("a withdrawn request cannot be taken: %v", err)
	}
	if pending, _ := s.Pending(ctx, claudeA); len(pending) != 0 {
		t.Fatalf("a withdrawn request is finished for its sender: %+v", pending)
	}
	// Sent again, the same words are a new request, not the withdrawn one.
	again, created, err := s.CreatePlainRequest(ctx, claudeA, FolderParty(folder), "/work/shop", "Run the backtest.", nil, OnReplyWake)
	if err != nil || !created || again.ID == request.ID {
		t.Fatalf("after a withdrawal the same request can be sent anew: %+v %v %v", again, created, err)
	}

	// A request a chat has taken, and one sent to a chat, cannot be withdrawn.
	s.MarkQueued(ctx, again.ID, "")
	if _, err := s.Take(ctx, again.ID, claudeB, false); err != nil {
		t.Fatal(err)
	}
	if err := s.Withdraw(ctx, again.ID, claudeA); !errors.Is(err, ErrNotWaiting) {
		t.Fatalf("a taken request is not withdrawn: %v", err)
	}
	direct, _ := s.CreateRequest(ctx, claudeA, codexR, "/work/shop", "For one chat.")
	if err := s.Withdraw(ctx, direct.ID, claudeA); !errors.Is(err, ErrNotWaiting) {
		t.Fatalf("a request sent to a chat is not withdrawn: %v", err)
	}
	// A retry of the same call after a chat took the request is still that
	// request, so nothing is sent twice.
	if same, created, err := s.CreatePlainRequest(ctx, claudeA, FolderParty(folder), "/work/shop", "Run the backtest.", nil, OnReplyWake); err != nil || created || same.ID != again.ID {
		t.Fatalf("a repeated request for a folder is the same request also once it is taken: %+v %v %v", same, created, err)
	}
}
