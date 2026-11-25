package hook

import (
	"context"
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"

	"github.com/realiti4/dengon/internal/store"
)

var (
	claudeA = store.Party{Host: "claude", Session: "chat-a"}
	codexR  = store.Party{Host: "codex", Session: "thread-r"}
)

func open(t *testing.T) *store.Store {
	t.Helper()
	s, err := store.Open(filepath.Join(t.TempDir(), "dengon.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	return s
}

func event(fields map[string]any) []byte {
	raw, _ := json.Marshal(fields)
	return raw
}

func prompt(session, turn, text string) []byte {
	return event(map[string]any{"hook_event_name": "UserPromptSubmit", "session_id": session, "cwd": "/project", "turn_id": turn, "prompt": text})
}

func stop(session, turn string, last any) []byte {
	return event(map[string]any{"hook_event_name": "Stop", "session_id": session, "cwd": "/project", "turn_id": turn, "last_assistant_message": last})
}

// The reviewer answers in its own chat. Its editor reports the
// request entering the chat, and at the end of that turn hands over the final
// message, which becomes the answer exactly as written.
func TestRequestIsPresentedThenAnsweredByTheFinalMessage(t *testing.T) {
	ctx := context.Background()
	st := open(t)
	request, _ := st.CreateRequest(ctx, claudeA, codexR, "/project", "Is the plan sound?")
	const answer = "Start with step one.\n\n| a | table |\n|---|---|\n\n\"quotes\" and ünïcode survive."

	out := Codex(ctx, st, "desk-1", prompt("thread-r", "turn-1", Marker(request.ID)+" Review request…\n\nIs the plan sound?"))
	if out.Stdout != "" {
		t.Fatalf("a prompt hook must print nothing, or it would add text to the chat: %q", out.Stdout)
	}
	got, _ := st.Get(ctx, request.ID)
	if !got.Presented || got.PresentedTurn != "turn:turn-1" || got.Answer != nil {
		t.Fatalf("after the prompt the request must be presented and unanswered: %+v", got)
	}
	if seen, ok, _ := st.LastSeen(ctx, codexR); !ok || seen.Project != "/project" || seen.Machine != "desk-1" {
		t.Fatalf("the reviewer's chat must be recorded as seen in its project, on its computer: %+v", seen)
	}

	out = Codex(ctx, st, "desk-1", stop("thread-r", "turn-1", answer))
	if out.Stdout != "{}" {
		t.Fatalf("Codex requires JSON from a Stop hook, got %q", out.Stdout)
	}
	got, _ = st.Get(ctx, request.ID)
	if got.Answer == nil || got.Answer.Body != answer || got.Answer.From != codexR {
		t.Fatalf("the final message must be stored as the answer, exactly: %+v", got.Answer)
	}
}

func TestAnOrdinaryTurnOfTheReviewerStoresNothing(t *testing.T) {
	ctx := context.Background()
	st := open(t)
	request, _ := st.CreateRequest(ctx, claudeA, codexR, "/project", "question")

	// The reviewer chats with its user before the request has even arrived.
	Codex(ctx, st, "desk-1", prompt("thread-r", "turn-0", "an ordinary message from the user"))
	Codex(ctx, st, "desk-1", stop("thread-r", "turn-0", "an ordinary reply"))
	// The request arrives, and then the user interjects in a later turn.
	Codex(ctx, st, "desk-1", prompt("thread-r", "turn-1", Marker(request.ID)+" question"))
	Codex(ctx, st, "desk-1", stop("thread-r", "turn-2", "a reply to something else"))
	Codex(ctx, st, "desk-1", stop("thread-r", "turn-1", "   "))
	Codex(ctx, st, "desk-1", stop("thread-r", "turn-1", nil))

	if got, _ := st.Get(ctx, request.ID); got.Answer != nil {
		t.Fatalf("only the final message of the request's own turn is an answer, got %+v", got.Answer)
	}
	Codex(ctx, st, "desk-1", stop("thread-r", "turn-1", "the real answer"))
	if got, _ := st.Get(ctx, request.ID); got.Answer == nil || got.Answer.Body != "the real answer" {
		t.Fatalf("the request's own turn must still be able to answer: %+v", got.Answer)
	}
}

func TestARequestTagInAnotherChatDoesNothing(t *testing.T) {
	ctx := context.Background()
	st := open(t)
	request, _ := st.CreateRequest(ctx, claudeA, codexR, "/project", "question")

	// The tag turns up in a chat the request was not addressed to, for example
	// because the user pasted it there.
	Codex(ctx, st, "desk-1", prompt("thread-other", "turn-9", Marker(request.ID)+" pasted text"))
	Codex(ctx, st, "desk-1", stop("thread-other", "turn-9", "an answer from the wrong chat"))
	Codex(ctx, st, "desk-1", prompt("thread-r", "turn-1", "[dengon request 0000000000000000] a tag for no request"))

	got, _ := st.Get(ctx, request.ID)
	if got.Presented || got.Answer != nil {
		t.Fatalf("a tag in another chat must neither present nor answer the request: %+v", got)
	}
}

func TestAnExplicitReplyWinsOverTheFinalMessage(t *testing.T) {
	ctx := context.Background()
	st := open(t)
	request, _ := st.CreateRequest(ctx, claudeA, codexR, "/project", "question")
	Codex(ctx, st, "desk-1", prompt("thread-r", "turn-1", Marker(request.ID)+" question"))
	st.StoreAnswer(ctx, request.ID, codexR, "the part the reviewer chose to send")

	out := Codex(ctx, st, "desk-1", stop("thread-r", "turn-1", "I replied with the part I chose."))
	if got, _ := st.Get(ctx, request.ID); got.Answer.Body != "the part the reviewer chose to send" {
		t.Fatalf("an answer sent on purpose must stand: %+v", got.Answer)
	}
	if strings.Contains(Describe(out.Trace), "stored the final message") {
		t.Fatalf("the trace must not claim the final message was sent: %s", Describe(out.Trace))
	}
	if _, answers, _ := st.Counts(ctx); answers != 1 {
		t.Fatalf("one answer in all, found %d", answers)
	}
}

// Without a turn id there is no telling which turn a final message belongs
// to, so nothing is matched. The request is still shown as having arrived,
// and the reviewer can answer it on purpose.
func TestWithoutATurnIDNothingIsMatchedByGuessing(t *testing.T) {
	ctx := context.Background()
	st := open(t)
	request, _ := st.CreateRequest(ctx, claudeA, codexR, "/project", "question")
	Codex(ctx, st, "desk-1", event(map[string]any{"hook_event_name": "UserPromptSubmit", "session_id": "thread-r", "cwd": "/project", "prompt": Marker(request.ID) + " question"}))
	Codex(ctx, st, "desk-1", event(map[string]any{"hook_event_name": "Stop", "session_id": "thread-r", "cwd": "/project", "last_assistant_message": "the end of some turn"}))
	Codex(ctx, st, "desk-1", stop("thread-r", "turn-7", "the end of another turn"))

	got, _ := st.Get(ctx, request.ID)
	if !got.Presented || got.Answer != nil {
		t.Fatalf("the request arrived, and no final message may be guessed to be its answer: %+v", got)
	}
	if _, created, err := st.StoreAnswer(ctx, request.ID, codexR, "sent on purpose"); err != nil || !created {
		t.Fatalf("an answer sent on purpose must still work: %v %v", created, err)
	}
}

// Two Claude chats share one Codex reviewer, the first review is interrupted,
// and each asker still receives only its own turn's answer.
func TestTwoAskersSharingAReviewerEachGetOnlyTheirOwnAnswer(t *testing.T) {
	ctx := context.Background()
	st := open(t)
	claudeB := store.Party{Host: "claude", Session: "chat-b"}
	first, _ := st.CreateRequest(ctx, claudeA, codexR, "/project", "the first question")
	second, _ := st.CreateRequest(ctx, claudeB, codexR, "/project", "the second question")

	// The first review enters the reviewer's chat and is interrupted: its turn
	// ends without a final message.
	Codex(ctx, st, "desk-1", prompt("thread-r", "turn-1", Marker(first.ID)+" Review request…\n\nthe first question"))
	Codex(ctx, st, "desk-1", stop("thread-r", "turn-1", nil))

	// The second review arrives, and its text quotes the first request, tag
	// and all, to ask what became of it.
	quoting := Marker(second.ID) + " Review request…\n\nthe second question\n\nEarlier I sent this and got no answer:\n> " + Marker(first.ID) + " Review request…"
	Codex(ctx, st, "desk-1", prompt("thread-r", "turn-2", quoting))
	Codex(ctx, st, "desk-1", stop("thread-r", "turn-2", "the answer to the second question"))

	gotFirst, _ := st.Get(ctx, first.ID)
	gotSecond, _ := st.Get(ctx, second.ID)
	if gotSecond.Answer == nil || gotSecond.Answer.Body != "the answer to the second question" {
		t.Fatalf("the second asker must get the answer of its own turn: %+v", gotSecond.Answer)
	}
	if gotFirst.Answer != nil {
		t.Fatalf("the first asker must not be handed the second review's answer: %+v", gotFirst.Answer)
	}
	if gotFirst.PresentedTurn != "turn:turn-1" {
		t.Fatalf("a quoted tag must not move the first request into the later turn: %q", gotFirst.PresentedTurn)
	}
	// Each asker sees only its own.
	if pending, _ := st.Pending(ctx, claudeB); len(pending) != 1 || pending[0].ID != second.ID {
		t.Fatalf("the second asker's pending list: %+v", pending)
	}
}

// The user asks the reviewer about a request and quotes its tag in the middle
// of an ordinary message. That is talk about the request, not its delivery:
// the reply to it must not travel back to the asker as the review.
func TestATagQuotedInsideAMessageIsNotADelivery(t *testing.T) {
	ctx := context.Background()
	st := open(t)
	request, _ := st.CreateRequest(ctx, claudeA, codexR, "/project", "question")

	Codex(ctx, st, "desk-1", prompt("thread-r", "turn-5", "Did you ever get this one? "+Marker(request.ID)+" It was about the plan."))
	Codex(ctx, st, "desk-1", stop("thread-r", "turn-5", "No, I never received that request."))

	got, _ := st.Get(ctx, request.ID)
	if got.Presented || got.Answer != nil {
		t.Fatalf("a quoted tag must neither present nor answer the request: presented=%v answer=%+v", got.Presented, got.Answer)
	}
	// The real delivery, with the tag opening the prompt, still works afterwards.
	Codex(ctx, st, "desk-1", prompt("thread-r", "turn-6", "  \n"+Marker(request.ID)+" Review request…"))
	Codex(ctx, st, "desk-1", stop("thread-r", "turn-6", "the review"))
	if got, _ := st.Get(ctx, request.ID); got.Answer == nil || got.Answer.Body != "the review" {
		t.Fatalf("the real delivery must still be answered: %+v", got.Answer)
	}
}

// A failed bookkeeping write must not cost an answer.
func TestAnAnswerIsCapturedEvenWhenPresenceCannotBeRecorded(t *testing.T) {
	ctx := context.Background()
	st := open(t)
	request, _ := st.CreateRequest(ctx, claudeA, codexR, "/project", "question")
	Codex(ctx, st, "desk-1", prompt("thread-r", "turn-1", Marker(request.ID)+" question"))
	if _, err := st.Exec(ctx, `DROP TABLE presence`); err != nil {
		t.Fatal(err)
	}
	out := Codex(ctx, st, "desk-1", stop("thread-r", "turn-1", "the answer"))
	if got, _ := st.Get(ctx, request.ID); got.Answer == nil || got.Answer.Body != "the answer" {
		t.Fatalf("the answer must be stored although presence could not be: %+v, trace %s", got.Answer, Describe(out.Trace))
	}
	if out.Stdout != "{}" {
		t.Fatalf("the hook must still answer Codex properly: %q", out.Stdout)
	}
}

func TestAHookNeverFailsAndItsTraceHoldsNoText(t *testing.T) {
	ctx := context.Background()
	st := open(t)
	for _, raw := range [][]byte{nil, []byte("not json"), []byte("{}"), []byte(`{"hook_event_name":"Stop"}`), []byte(`[1,2]`)} {
		out := Codex(ctx, st, "desk-1", raw) // must not panic
		if strings.Contains(string(raw), `"Stop"`) && out.Stdout != "{}" {
			t.Fatalf("a Stop hook must always print JSON, got %q for %s", out.Stdout, raw)
		}
	}
	request, _ := st.CreateRequest(ctx, claudeA, codexR, "/project", "question")
	const secretPrompt, secretAnswer = "the user's private words", "the reviewer's private words"
	one := Codex(ctx, st, "desk-1", prompt("thread-r", "turn-1", Marker(request.ID)+" "+secretPrompt))
	two := Codex(ctx, st, "desk-1", stop("thread-r", "turn-1", secretAnswer))
	for _, line := range []string{Describe(one.Trace), Describe(two.Trace)} {
		if strings.Contains(line, secretPrompt) || strings.Contains(line, secretAnswer) {
			t.Fatalf("the hook log must never hold prompt or answer text: %s", line)
		}
		if !strings.Contains(line, "thread-r") || !strings.Contains(line, "turn-1") {
			t.Fatalf("the hook log should name the chat and the turn: %s", line)
		}
	}
}
