package server

import (
	"context"
	"fmt"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/realiti4/dengon/internal/store"
)

// listedChat is one chat in the list, with what a reader can know it by.
type listedChat struct {
	store.Presence
	names []string
	title string
}

// chatListRule says who decides where a message goes. It closes every list.
const chatListRule = "Which chat a message goes to: work it out from what the user said, using the names and the titles above. " +
	"If their words fit one chat and no other, send to it without asking: `to` is its name exactly as shown, or its id if it has no name. " +
	"If they fit two or more, ask the user, offering the chats by name and title, never by id. " +
	"If the user means a project and no chat here fits, set `to` to the full path of the project's folder: the message waits there, and a Claude chat in that folder takes it when the user tells that chat to pick it up. " +
	"A chat that should be here and is not: the user sends any message in it and asks again. " +
	"A chat needs no name to be sent to; the user can still give one, by telling a chat \"you are <name>\"."

// toldWhere asks the agent to name the destination to the user. The agent may
// have chosen the chat from the user's words, and the user can catch a wrong
// choice only if they are told which chat it was.
const toldWhere = "In your reply, tell the user which chat it went to, by its name or its title."

// chatList is the one list of the chats a message can go to: Claude and Codex
// chats together, each with the names the user gave it and the title on its
// tab, those working in the asking chat's project first.
//
// The tool finds a chat only under a name given exactly, or by its id. It
// does not guess from words that are close. A person names a chat one way
// and refers to it another, and matching their words to one of a handful of
// chats is what the asking agent does well and a rule in the tool does badly:
// two names that begin alike would have the tool choosing. So the tool's part
// is to show everything a chat is known by, and the agent's part is to send
// when the user's words fit one chat and to ask when they do not.
//
// Listed are: every chat the user has named, wherever it works; this chat's
// reviewer; Claude chats seen running in the last three minutes; and Codex
// chats that have had a turn in this project. Any other chat offers nothing
// to know it by, or belongs to other work, and is counted and not listed.
// Chats without a name are cut by number, the most recently seen first.
func (h *handlers) chatList(ctx context.Context, me store.Party) string {
	project := h.projectFor(ctx, me)
	var seen []store.Presence
	for _, host := range []string{"claude", "codex"} {
		chats, err := h.cfg.Store.Seen(ctx, host, "", time.Time{})
		if err != nil {
			return "The chats could not be listed: " + err.Error()
		}
		seen = append(seen, chats...)
	}
	sort.SliceStable(seen, func(i, j int) bool { return seen[i].LastSeen.After(seen[j].LastSeen) })
	reviewer, paired, _ := h.cfg.Store.PairOf(ctx, me)

	var here, elsewhere []listedChat
	unnamedHere, unnamedElsewhere, cut, unlisted := 0, 0, 0, 0
	for _, chat := range seen {
		if chat.Party == me {
			continue
		}
		names, _ := h.cfg.Store.NamesOf(ctx, chat.Party)
		sameProject := project != "" && chat.Project == project
		if len(names) == 0 && !(paired && chat.Party == reviewer) {
			running := chat.Party.Host == "claude" && time.Since(chat.LastSeen) <= runningWithin
			if !running && !(chat.Party.Host == "codex" && sameProject) {
				unlisted++
				continue
			}
			count := &unnamedElsewhere
			if sameProject {
				count = &unnamedHere
			}
			if *count == listedChats {
				cut++
				continue
			}
			*count++
		}
		entry := listedChat{Presence: chat, names: names}
		if sameProject {
			here = append(here, entry)
		} else {
			elsewhere = append(elsewhere, entry)
		}
	}
	missing := "A Claude chat is seen once it has been used, or reloaded, after Dengon was installed, and a Codex chat once it has had a turn; a tab that is merely open is not seen."
	if len(here)+len(elsewhere) == 0 {
		none := "No other chat is known yet. " + missing
		if unlisted > 0 {
			none = fmt.Sprintf("No other chat can be listed: %s seen, having no name and either not seen running lately or being a Codex chat of another project. %s", counted(unlisted, "was", "were"), missing)
		}
		return none + " The user sends any message in the chat they mean, or tells it \"you are <name>\", and asks again."
	}

	// The titles of the Codex chats are fetched in one go, for those that
	// are shown and no others.
	var codex []store.Presence
	for _, group := range [][]listedChat{here, elsewhere} {
		for _, chat := range group {
			if chat.Party.Host == "codex" {
				codex = append(codex, chat.Presence)
			}
		}
	}
	codexTitles := h.titles(ctx, codex...)
	title := func(chat listedChat) string {
		if chat.Party.Host == "codex" {
			return codexTitles[chat.Party.Session]
		}
		return h.claudeTitle(chat.Party, chat.Project)
	}

	lines := []string{"The chats Dengon knows on this computer, other than this one. A chat's names, in quotes, are what the user called it; the title is what its tab shows."}
	for _, group := range []struct {
		head        string
		chats       []listedChat
		sameProject bool
	}{
		{fmt.Sprintf("In this project (%s):", filepath.Base(project)), here, true},
		{"In other projects:", elsewhere, false},
	} {
		if len(group.chats) == 0 {
			continue
		}
		lines = append(lines, group.head)
		for _, chat := range group.chats {
			chat.title = title(chat)
			lines = append(lines, h.chatLine(ctx, me, chat, group.sameProject, paired && chat.Party == reviewer))
		}
	}
	if cut > 0 {
		lines = append(lines, fmt.Sprintf("%s without a name, seen longer ago, %s not shown.", counted(cut, "more chat", "more chats"), isAre(cut)))
	}
	if unlisted > 0 {
		lines = append(lines, fmt.Sprintf("%s %s not listed, having no name and either not seen running lately or being a Codex chat of another project.", counted(unlisted, "chat", "chats"), isAre(unlisted)))
	}
	return strings.Join(append(lines, chatListRule), "\n")
}

// chatLine describes one chat, most telling part first: what the user called
// it, which editor it is in, the title on its tab, where it works when that
// is another project, and when it was last seen. The id comes last and on a
// line of its own: it is what a call needs and means nothing to a person.
func (h *handlers) chatLine(ctx context.Context, me store.Party, chat listedChat, sameProject, isReviewer bool) string {
	parts := []string{"no name"}
	if len(chat.names) > 0 {
		quoted := make([]string, len(chat.names))
		for i, name := range chat.names {
			quoted[i] = fmt.Sprintf("%q", name)
		}
		parts[0] = strings.Join(quoted, ", ")
	}
	parts = append(parts, editorOf(chat.Party)+" chat")
	// What the user sees on the chat's tab. It is the best thing to know a
	// chat by after its name, and it is only shown: a title is no address.
	if chat.title != "" {
		parts = append(parts, fmt.Sprintf("%q on its tab", chat.title))
	}
	if !sameProject && chat.Project != "" {
		parts = append(parts, "in "+chat.Project)
	}
	if chat.Machine != "" && chat.Machine != h.cfg.Machine {
		parts = append(parts, "on "+chat.Machine)
	}
	// For a Claude chat "seen" is its own server reporting, once a minute
	// while the chat runs. For a Codex chat it is the chat's last turn.
	switch {
	case chat.Party.Host == "codex":
		parts = append(parts, "last seen "+clock(chat.LastSeen))
	case time.Since(chat.LastSeen) <= runningWithin:
		parts = append(parts, "seen running in the last three minutes")
	default:
		parts = append(parts, "last seen running "+clock(chat.LastSeen))
	}
	if isReviewer {
		parts = append(parts, "this chat's reviewer")
	}
	line := "- " + strings.Join(parts, " · ") + "\n  id " + chat.Party.String()
	// A chat that has been written to before is also known by that. It is
	// the latest request between the two, whichever of them sent it. It says
	// nothing about who spoke last, since a reply is not a request, nor
	// about whether the request arrived.
	if last, found, _ := h.cfg.Store.LastExchange(ctx, me, chat.Party); found {
		direction := "from this chat to it"
		if last.Asker == chat.Party {
			direction = "from it to this chat"
		}
		line += fmt.Sprintf("\n  latest request between the two, %s, %s: %s", direction, clock(last.CreatedAt), firstLine(last.Body))
	}
	return line
}

// counted writes a number with the word that fits it.
func counted(n int, one, many string) string {
	if n == 1 {
		return "1 " + one
	}
	return fmt.Sprintf("%d %s", n, many)
}

func isAre(n int) string {
	if n == 1 {
		return "is"
	}
	return "are"
}
