// Package hook handles the events an editor reports about a chat. On the
// Codex side these events do three jobs: they show which Codex chats are in
// use, they confirm that a review request entered the reviewer's chat, and
// they hand over the reviewer's final message as its answer.
package hook

import (
	"context"
	"encoding/json"
	"fmt"
	"regexp"
	"sort"
	"strings"

	"github.com/realiti4/dengon/internal/store"
)

// Marker returns the tag that opens every request delivered to a reviewer.
// The reviewer's own hook recognises it in the prompt.
func Marker(requestID string) string { return "[dengon request " + requestID + "]" }

// Only a tag that opens the prompt counts. The tool puts it there; a tag
// further down is text that someone quoted, for example an earlier request
// pasted into a later one, and must not be taken for a delivery.
var markerPattern = regexp.MustCompile(`^\s*\[dengon request ([0-9a-z]{16})\]`)

// Outcome is what a hook run produced.
type Outcome struct {
	// Stdout is printed for the editor. Codex requires JSON from a Stop hook
	// and treats plain text from other hooks as context for the model, so it
	// is "{}" for Stop and empty otherwise. A hook never adds text to a chat.
	Stdout string
	// Trace describes the event and what was done with it, for the hook log.
	// It holds field names, lengths and ids only, never the text of a prompt
	// or an answer.
	Trace map[string]any
}

// Codex handles one Codex hook event, given the name of this computer and the
// JSON Codex wrote to the hook's standard input. It never fails: a hook that errors would get in the
// way of the chat it is attached to.
func Codex(ctx context.Context, st *store.Store, machine string, raw []byte) Outcome {
	var fields map[string]json.RawMessage
	var in struct {
		Event   string  `json:"hook_event_name"`
		Session string  `json:"session_id"`
		Cwd     string  `json:"cwd"`
		TurnID  string  `json:"turn_id"`
		Prompt  string  `json:"prompt"`
		Last    *string `json:"last_assistant_message"`
	}
	out := Outcome{Trace: map[string]any{"host": "codex"}}
	if err := json.Unmarshal(raw, &fields); err != nil {
		out.Trace["did"] = "ignored: input was not JSON"
		return out
	}
	_ = json.Unmarshal(raw, &in)
	names := make([]string, 0, len(fields))
	for name := range fields {
		names = append(names, name)
	}
	sort.Strings(names)
	out.Trace["event"], out.Trace["session"], out.Trace["turn"] = in.Event, in.Session, in.TurnID
	out.Trace["fields"], out.Trace["prompt_length"] = names, len(in.Prompt)
	if in.Last != nil {
		out.Trace["last_message_length"] = len(*in.Last)
	}
	if in.Event == "Stop" {
		out.Stdout = "{}"
	}
	if in.Session == "" {
		out.Trace["did"] = "ignored: no session id"
		return out
	}
	me := store.Party{Host: "codex", Session: in.Session}
	// Recording that the chat was seen is bookkeeping. If it fails, the event
	// is still handled: losing an answer over it would be far worse.
	out.Trace["did"] = "recorded presence"
	if err := st.Touch(ctx, me, in.Cwd, machine, in.Event); err != nil {
		out.Trace["did"] = "could not record presence (" + err.Error() + ")"
	}

	switch in.Event {
	case "UserPromptSubmit":
		// A request this chat was asked to review has just entered it. One
		// prompt carries at most one request, so one turn answers at most one.
		match := markerPattern.FindStringSubmatch(in.Prompt)
		if match == nil {
			return out
		}
		request, err := st.Get(ctx, match[1])
		if err != nil || request.Reviewer != me {
			out.Trace["did"] = "saw a request tag that is not addressed to this chat: " + match[1]
			return out
		}
		if err := st.AddReceipt(ctx, request.ID, "presented", "turn:"+in.TurnID); err != nil {
			out.Trace["did"] = "could not record presented: " + err.Error()
			return out
		}
		out.Trace["did"] = "request " + request.ID + " presented"
	case "Stop":
		if in.Last == nil || strings.TrimSpace(*in.Last) == "" {
			return out
		}
		request, ok := answeredBy(ctx, st, me, in.TurnID)
		if !ok {
			return out // an ordinary turn of this chat, nothing to do with a review
		}
		_, created, err := st.StoreAnswer(ctx, request.ID, me, *in.Last)
		switch {
		case err != nil:
			out.Trace["did"] = "could not store the answer to " + request.ID + ": " + err.Error()
		case created:
			out.Trace["did"] = "stored the final message as the answer to " + request.ID
		default:
			// The reviewer already sent an answer on purpose with `reply`.
			out.Trace["did"] = "request " + request.ID + " already had an answer; the final message was not sent"
		}
	}
	return out
}

// answeredBy finds the request whose turn has just ended in this chat: the
// one that was presented at the start of this same turn, by its turn id.
//
// Without a turn id there is no way to know which turn a final message
// belongs to, so nothing is matched: guessing could hand one conversation's
// words to another. The reviewer can still answer such a request on purpose
// with the `reply` tool.
func answeredBy(ctx context.Context, st *store.Store, reviewer store.Party, turnID string) (store.Request, bool) {
	if turnID == "" {
		return store.Request{}, false
	}
	waiting, err := st.AwaitingAnswer(ctx, reviewer)
	if err != nil {
		return store.Request{}, false
	}
	for _, request := range waiting {
		if request.Presented && request.PresentedTurn == "turn:"+turnID {
			return request, true
		}
	}
	return store.Request{}, false
}

// Describe renders a trace as one log line.
func Describe(trace map[string]any) string {
	line, err := json.Marshal(trace)
	if err != nil {
		return fmt.Sprintf(`{"did":"trace could not be written: %s"}`, err)
	}
	return string(line)
}
