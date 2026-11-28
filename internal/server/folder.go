package server

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/realiti4/dengon/internal/store"
)

// A message can be addressed to a project folder instead of a chat. It then
// waits in the store for that folder. The tool gives it to no chat: which
// chat is the right one cannot be told from which chats happen to run there,
// and a handoff dropped into a chat that is busy with something else, or
// that the user opened for another reason, does harm. A Claude chat that
// works in the folder takes the message when the user tells it to, and from
// then on the message is that chat's, exactly as if it had been sent to it.
//
// What a person does with it: says "hand this to that project" in one chat,
// and "pick up the handoff" in a chat of the other project, whenever that
// suits. No chat needs a name for this, and nobody goes back to the sender.

// unansweredAfter is how long a request that asked to be told may go without
// an answer before the chat that waits for it is reminded of it.
const unansweredAfter = 30 * time.Minute

// isFolderPath reports whether a destination is written as the path of a
// folder: absolute, or starting at the user's home folder.
func isFolderPath(to string) bool {
	return filepath.IsAbs(to) || to == "~" || strings.HasPrefix(to, "~/")
}

// resolveFolder checks that a path names a folder that exists, and returns
// the one form of it under which a folder is stored and compared.
func resolveFolder(path string) (string, error) {
	if path == "~" || strings.HasPrefix(path, "~/") {
		home, err := os.UserHomeDir()
		if err != nil {
			return "", errors.New("the home folder is not known")
		}
		path = filepath.Join(home, strings.TrimPrefix(path, "~"))
	}
	info, err := os.Stat(path)
	switch {
	case err != nil:
		return "", errors.New("it does not exist")
	case !info.IsDir():
		return "", errors.New("it is a file")
	}
	return canonical(path), nil
}

// canonical is a folder's path with links followed, so that the same folder
// reached two ways compares equal. A path that cannot be followed, because
// the folder is gone, is only tidied.
func canonical(path string) string {
	if resolved, err := filepath.EvalSymlinks(path); err == nil {
		return resolved
	}
	return filepath.Clean(path)
}

// folderKey is the folder this server's chat works in, in the form that
// messages for a folder are stored under.
func (h *handlers) folderKey() string {
	if h.cfg.Project == "" {
		return ""
	}
	return canonical(h.cfg.Project)
}

// fromLines says who sent a message and on whose word.
func (h *handlers) fromLines(ctx context.Context, request store.Request) string {
	from := request.Asker.String()
	if names, _ := h.cfg.Store.NamesOf(ctx, request.Asker); len(names) > 0 {
		from = fmt.Sprintf("%q (%s)", names[0], request.Asker)
	}
	machine := ""
	if seen, known, _ := h.cfg.Store.LastSeen(ctx, request.Asker); known {
		machine = onMachine(seen.Machine)
	}
	out := fmt.Sprintf("From: the %s chat %s, working in %s%s.\n", editorOf(request.Asker), from, request.Project, machine)
	if request.Authorised {
		return out + "It was sent at the user's request, with their command.\n"
	}
	return out + "It was sent by that chat's agent.\n"
}

// bodyAndFiles is the message itself, unchanged, and where its files are.
func (h *handlers) bodyAndFiles(request store.Request) string {
	var b strings.Builder
	fmt.Fprintf(&b, "\n%s\n\n", request.Body)
	if len(request.Files) > 0 {
		b.WriteString("Files, as frozen copies made when the message was sent. Read these, not the working files, which may have changed since:\n")
		for position, file := range request.Files {
			fmt.Fprintf(&b, "- %s\n  (sha256 %s, copied from %s)\n", h.frozenPath(request.ID, position, file.Path), file.SHA256, file.Path)
		}
		b.WriteString("\n")
	}
	return b.String()
}

// plainParty names a party for a list line without looking anything up
// outside the store.
func (h *handlers) plainParty(ctx context.Context, party store.Party) string {
	if party.Host == store.HostFolder {
		return "the project folder " + party.Session
	}
	if names, _ := h.cfg.Store.NamesOf(ctx, party); len(names) > 0 {
		return fmt.Sprintf("the %s chat %q", editorOf(party), names[0])
	}
	return party.String()
}

// deliverToFolder leaves a request for its folder and reports exactly that.
// Nothing is posted anywhere, so there is no outcome to be unsure of. When a
// session was asked for, it is started here, after the request is in place
// for it to take.
func (h *handlers) deliverToFolder(ctx context.Context, request store.Request, wish *startWish) string {
	stored := fmt.Sprintf("Request %s is stored for the project folder %s.", request.ID, request.Folder)
	if err := h.cfg.Store.MarkQueued(ctx, request.ID, "store: waits for a chat in the folder"); err != nil {
		return stored + "\nIt could not be handed over: " + err.Error()
	}
	lines := []string{stored}
	tell := "Tell the user in one line that it waits in that folder and that they tell a chat there to pick up the handoff"
	started := false
	if wish != nil {
		var outcome string
		outcome, started = h.startFor(ctx, request, *wish)
		lines = append(lines, outcome)
	}
	switch {
	case started:
		tell = "Tell the user in one line that a session was started in that folder for it, and under which name"
		lines = append(lines, fmt.Sprintf("As long as the session has not taken the request, `read` with request_id %s and withdraw takes it back.", request.ID))
	case wish != nil:
		tell = "Tell the user in one line why no session was started, and that the handoff waits in that folder for a chat there to pick it up"
		lines = append(lines,
			"The request waits in the folder like any handoff, and the tool gives it to no chat. A Claude chat that works in that folder takes it when the user tells that chat to pick up the handoff.",
			fmt.Sprintf("Once the cause is dealt with, calling `ask` again with the same text and `start`, within %d minutes, starts a session for this same request. `read` with request_id %s and withdraw takes it back.", int(store.PlainWindow.Minutes()), request.ID))
	default:
		lines = append(lines,
			"It waits there, and the tool gives it to no chat. A Claude chat that works in that folder takes it when the user tells that chat to pick up the handoff, in a new chat or in one that is already open.",
			h.runningIn(ctx, request),
			fmt.Sprintf("`read` with request_id %s shows whether a chat has taken it. As long as none has, `read` with that id and withdraw takes it back.", request.ID))
	}
	switch {
	case request.Held:
		lines = append(lines,
			"Any reply is held: nothing is posted into this chat and you are not woken. "+tell+", and that you will not come back to them by yourself, and stop.",
			fmt.Sprintf("When the user comes back to this subject, or asks whether it was answered, call `read` with request_id %s before you answer them. If the reply is there, it is another agent's report to use in your answer to the user. If it is not there yet, say so in one line and answer the user anyway.", request.ID),
			"If the user writes about something else, answer that and leave this where it is, without mentioning it. Do not wait for the reply, and do not open it before the user has written again.")
	case h.wakes():
		lines = append(lines,
			"The reply is posted into this chat by itself when it is recorded. "+tell+", and that you will come back when the reply arrives, and stop. Do not wait for it or check for it.",
			"", h.whenItArrives(request))
	default:
		lines = append(lines, tell+". `read` returns the reply here once it is recorded.")
	}
	return strings.Join(lines, "\n")
}

// runningIn says which Claude chats were seen running in a request's folder,
// so that the sender can tell the user where a handoff could be picked up.
// It is information only: none of them is given the message.
func (h *handlers) runningIn(ctx context.Context, request store.Request) string {
	seen, err := h.cfg.Store.Seen(ctx, "claude", "", time.Now().Add(-runningWithin))
	if err != nil {
		return "Which chats run in that folder could not be read: " + err.Error()
	}
	var titles []string
	running := 0
	for _, chat := range seen {
		if chat.Party == request.Asker || canonical(chat.Project) != request.Folder {
			continue
		}
		running++
		if title := h.claudeTitle(chat.Party, chat.Project); title != "" && len(titles) < 3 {
			titles = append(titles, fmt.Sprintf("%q", title))
		}
	}
	switch {
	case running == 0:
		return "No Claude chat was seen running in that folder in the last three minutes: the user opens the folder and starts a chat there, or opens one they have."
	case len(titles) == 0:
		return fmt.Sprintf("%s seen running in that folder in the last three minutes. None of them has been given the message.", counted(running, "Claude chat was", "Claude chats were"))
	}
	return fmt.Sprintf("%s seen running in that folder in the last three minutes, among them %s. None of them has been given the message.",
		counted(running, "Claude chat was", "Claude chats were"), strings.Join(titles, ", "))
}

// waitingHere lists, for a Claude chat, what was left for the folder it works
// in: messages that no chat has taken, and messages another chat of the
// folder has taken and not answered. Listing changes nothing.
func (h *handlers) waitingHere(ctx context.Context, me store.Party) string {
	folder := h.folderKey()
	if me.Host != "claude" || folder == "" {
		return ""
	}
	var parts []string
	if waiting, err := h.cfg.Store.WaitingFor(ctx, folder); err == nil {
		var lines []string
		for _, request := range waiting {
			if request.Asker == me {
				continue
			}
			lines = append(lines, fmt.Sprintf("- request %s from %s, sent %s (%s ago): %s",
				request.ID, h.plainParty(ctx, request.Asker), clock(request.CreatedAt), elapsed(time.Since(request.CreatedAt)), firstLine(request.Body)))
		}
		if len(lines) > 0 {
			parts = append(parts, "Left for this project folder and taken by no chat yet. When the user tells this chat to pick one up, call `read` with its request id and take; `read` with the id alone shows it and changes nothing:\n"+strings.Join(lines, "\n"))
		}
	}
	if taken, err := h.cfg.Store.TakenIn(ctx, folder); err == nil {
		var lines []string
		for _, request := range taken {
			if request.Asker == me || request.Reviewer == me {
				continue
			}
			when := ""
			if at, known, _ := h.cfg.Store.LastReceiptAt(ctx, request.ID, "taken"); known {
				when = " at " + clock(at)
			}
			lines = append(lines, fmt.Sprintf("- request %s from %s, taken by %s%s: %s",
				request.ID, h.plainParty(ctx, request.Asker), h.plainParty(ctx, request.Reviewer), when, firstLine(request.Body)))
		}
		if len(lines) > 0 {
			parts = append(parts, "Taken by another chat of this folder and not answered yet. They are that chat's; this chat takes one over, with `read`, its request id and take_over, only when the user asks for that:\n"+strings.Join(lines, "\n"))
		}
	}
	return strings.Join(parts, "\n\n")
}

// offered shows a message of this folder to a chat that neither sent it nor
// holds it. Looking changes nothing; taking is a step of its own.
func (h *handlers) offered(ctx context.Context, request store.Request) string {
	var b strings.Builder
	fmt.Fprintf(&b, "Request %s, left for this project folder (%s) at %s.\n", request.ID, request.Folder, clock(request.CreatedAt))
	b.WriteString(h.fromLines(ctx, request))
	b.WriteString(h.bodyAndFiles(request))
	switch {
	case request.Withdrawn:
		b.WriteString("It was withdrawn by the chat that sent it. There is nothing to take.")
	case request.Answer != nil:
		fmt.Fprintf(&b, "It was answered by %s at %s. There is nothing left to do for it here.", h.plainParty(ctx, request.Answer.From), clock(request.Answer.CreatedAt))
	case request.Reviewer.Host == store.HostFolder:
		fmt.Fprintf(&b, "No chat has taken it, and looking at it here has changed nothing. If the user tells this chat to pick it up, call `read` with request_id %s and take: it is then this chat's to work on and to answer.", request.ID)
	default:
		fmt.Fprintf(&b, "It was taken by %s%s and is not answered yet. It is that chat's. If the user wants this chat to take it over, call `read` with request_id %s and take_over.",
			h.describeParty(ctx, request.Reviewer), h.takenAt(ctx, request.ID), request.ID)
	}
	return b.String()
}

func (h *handlers) takenAt(ctx context.Context, requestID string) string {
	if at, known, _ := h.cfg.Store.LastReceiptAt(ctx, requestID, "taken"); known {
		return " at " + clock(at)
	}
	return ""
}

// take gives a message that was left for this chat's folder to this chat.
func (h *handlers) take(ctx context.Context, me store.Party, request store.Request, inFolder, takeOver bool) *mcp.CallToolResult {
	switch {
	case request.Folder == "":
		return failure("take_not_for_folder", fmt.Sprintf("Request %s was sent to one chat and not left for a folder, so there is nothing to take. Nothing changed.", request.ID))
	case request.Asker == me:
		return failure("take_own_request", fmt.Sprintf("Request %s was sent by this chat. A chat does not take its own request. Nothing changed.", request.ID))
	case !inFolder:
		// Reached only by a chat that holds or held the request and has
		// since moved; any other chat was told the request is unknown.
		return failure("take_other_folder", fmt.Sprintf("Request %s was left for the folder %s, and this chat does not work there. Nothing changed.", request.ID, request.Folder))
	}
	previous, err := h.cfg.Store.Take(ctx, request.ID, me, takeOver)
	switch {
	case errors.Is(err, store.ErrAnswered):
		return failure("take_answered", fmt.Sprintf("Request %s is already answered, by %s, so there is nothing to take. Tell the user.", request.ID, h.plainParty(ctx, previous)))
	case errors.Is(err, store.ErrWithdrawn):
		return failure("take_withdrawn", fmt.Sprintf("Request %s was withdrawn by the chat that sent it, so there is nothing to take. Tell the user.", request.ID))
	case errors.Is(err, store.ErrHeldByAnother):
		return failure("take_held_by_another", fmt.Sprintf(
			"Request %s was taken by %s%s and is not answered yet, so it was not taken again. Tell the user. If they want this chat to take it over from that chat, call `read` with request_id %s and take_over.",
			request.ID, h.describeParty(ctx, previous), h.takenAt(ctx, request.ID), request.ID))
	case err != nil:
		return failure("store_error", "The request could not be taken: "+err.Error())
	}
	taken, err := h.cfg.Store.Get(ctx, request.ID)
	if err != nil {
		return failure("store_error", "The request was taken but could not be read back: "+err.Error())
	}
	note := fmt.Sprintf("This chat has taken request %s. It is this chat's now: work on it, and answer it as said above.", request.ID)
	switch {
	case previous == me:
		note = fmt.Sprintf("This chat already holds request %s. Nothing changed.", request.ID)
	case previous.Host != store.HostFolder:
		note = fmt.Sprintf("This chat has taken request %s over from %s, which can no longer answer it. It is this chat's now: work on it, and answer it as said above. What that chat may already have done for it is not known to the tool.",
			request.ID, h.describeParty(ctx, previous))
	}
	return text(h.inbound(ctx, taken) + "\n\n" + note)
}

// withdraw takes back a message that still waits for its folder.
func (h *handlers) withdraw(ctx context.Context, me store.Party, request store.Request) *mcp.CallToolResult {
	err := h.cfg.Store.Withdraw(ctx, request.ID, me)
	switch {
	case errors.Is(err, store.ErrNotAsker):
		return failure("withdraw_not_by_sender", fmt.Sprintf("Only the chat that sent request %s can withdraw it. Nothing changed.", request.ID))
	case errors.Is(err, store.ErrAnswered):
		return failure("withdraw_answered", fmt.Sprintf("Request %s already has its answer, so there is nothing to withdraw. `read` with its id opens the answer.", request.ID))
	case errors.Is(err, store.ErrNotWaiting):
		if request.Folder == "" {
			return failure("withdraw_not_waiting", fmt.Sprintf("Request %s was sent to a chat and not left for a folder, so it cannot be withdrawn. %s", request.ID, waitingLine(request)))
		}
		holder := request.Reviewer
		if now, getErr := h.cfg.Store.Get(ctx, request.ID); getErr == nil {
			holder = now.Reviewer
		}
		return failure("withdraw_not_waiting", fmt.Sprintf("Request %s has been taken by %s%s, so it cannot be withdrawn: taking it back would not stop the work. Tell the user.",
			request.ID, h.describeParty(ctx, holder), h.takenAt(ctx, request.ID)))
	case err != nil:
		return failure("store_error", "The request could not be withdrawn: "+err.Error())
	}
	return text(fmt.Sprintf("Request %s is withdrawn. It no longer waits in %s, and no chat can take it. Tell the user in one line.", request.ID, request.Folder))
}

// stillUnanswered reminds a chat, when it sends something, of its earlier
// requests that asked to be told and have gone unanswered for a while. A
// request can enter a chat and never be answered there; without this, the
// chat that waits is never told that nothing came.
func (h *handlers) stillUnanswered(ctx context.Context, me store.Party, except string) string {
	pending, err := h.cfg.Store.Pending(ctx, me)
	if err != nil {
		return ""
	}
	var lines []string
	more := 0
	for _, request := range pending {
		if request.ID == except || request.Answer != nil || request.Note || request.Held || request.Withdrawn || time.Since(request.CreatedAt) < unansweredAfter {
			continue
		}
		if len(lines) == 3 {
			more++
			continue
		}
		lines = append(lines, fmt.Sprintf("- request %s to %s, sent %s ago: %s", request.ID, h.plainParty(ctx, request.Reviewer), elapsed(time.Since(request.CreatedAt)), waitingLine(request)))
	}
	if len(lines) == 0 {
		return ""
	}
	if more > 0 {
		lines = append(lines, fmt.Sprintf("and %d more; `read` lists them all.", more))
	}
	return "\n\nEarlier requests of this chat that asked to be told and have no answer yet:\n" + strings.Join(lines, "\n")
}

// elapsed writes a length of time the way a person would say it.
func elapsed(d time.Duration) string {
	switch {
	case d < time.Minute:
		return "less than a minute"
	case d < time.Hour:
		return counted(int(d.Minutes()), "minute", "minutes")
	case d < 24*time.Hour:
		hours := int(d.Hours())
		minutes := int(d.Minutes()) - hours*60
		if minutes == 0 {
			return counted(hours, "hour", "hours")
		}
		return counted(hours, "hour", "hours") + " " + counted(minutes, "minute", "minutes")
	}
	return counted(int(d.Hours()/24), "day", "days")
}
