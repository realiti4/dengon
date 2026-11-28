package server

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/realiti4/dengon/internal/claude"
	"github.com/realiti4/dengon/internal/store"
)

// A message that goes to a project folder can have a session started for it:
// a Claude Code session in that folder, in the background, whose first step
// is to take the message. The user then does not have to open the folder and
// tell a chat to pick the handoff up.
//
// What keeps it in hand:
//
//   - Sessions are started only in folders the user has allowed, with a
//     command of their own (`dengon start allow`). Claude Code's own rule
//     applies as well: it starts nothing in a folder it was never told to
//     trust.
//   - A request gets one session, and only so many started sessions are at
//     work at once (store.StartLimit).
//   - A session that runs in the background cannot have sessions started, so
//     a started session starts no further one.
//   - The message is never part of what the session is started with. The
//     session is told which request to take, and taking is the one step only
//     one chat can win; so the message arrives once, whoever takes it.
//
// A started session stands in for the chat the user would have opened in
// that folder, so it works as that chat would: on the project's files, with
// what is uncommitted and untracked there, and asking before it commits.
// Claude Code's own way for a background session, a git worktree of its own
// in which it commits and pushes a branch by itself, is used when the user
// asks for the session to work apart.
//
// The allowance says that sessions may be started in a folder. It does not
// say who asked for each one: like every plain request, a start is the
// sending agent's, normally because the user asked for it.

// startedTools are the tools a started session may call without being asked:
// the two it needs to take its request and to answer it. Without them a
// session whose permission mode asks about every tool would stop at its
// first step with nobody there to answer.
var startedTools = []string{"mcp__dengon__read", "mcp__dengon__reply"}

var (
	modelPattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._:\[\]-]{0,79}$`)
	efforts      = map[string]bool{"low": true, "medium": true, "high": true, "xhigh": true, "max": true}
)

// startWish is a start that was asked for and passed every check that can be
// made before the request is stored.
type startWish struct {
	model, effort string
	allowance     store.Allowance
	// worktree: the session is to work in a git worktree of its own.
	worktree bool
	// beside names the other Claude sessions at work in the folder at this
	// moment; a session without a name is an empty entry.
	beside []string
}

const withoutStart = "Without `start` the message waits in the folder until a chat there picks it up."

// wishToStart checks a call that asks for a session to be started, before
// anything is stored, so that a start that cannot happen leaves nothing
// behind. It returns nil and no refusal for a call that asks for none.
func (h *handlers) wishToStart(ctx context.Context, me, to store.Party, in askInput, files []store.File, spared string) (*startWish, *mcp.CallToolResult) {
	model, effort := strings.TrimSpace(in.Model), strings.ToLower(strings.TrimSpace(in.Effort))
	if !in.Start {
		if model != "" || effort != "" || in.Worktree {
			return nil, failure("start_options_without_start", "`model`, `effort` and `worktree` say how a started session runs, and this call does not ask for one to be started. Nothing was stored."+spared+" Leave them out, or set `start`.")
		}
		return nil, nil
	}
	if to.Host != store.HostFolder {
		return nil, failure("start_without_folder", "A session is started for a message that goes to a project folder, and `to` is not the path of a folder here. Nothing was stored."+spared+
			" To have a session started, set `to` to the full path of the project's folder. To send to that chat, leave `start` out.")
	}
	if h.cfg.Start == nil || h.cfg.Sessions == nil {
		return nil, failure("start_unavailable", "This server was started without a way to start sessions. Nothing was stored."+spared+" "+withoutStart)
	}
	if model != "" && !modelPattern.MatchString(model) {
		return nil, failure("invalid_model", fmt.Sprintf("The model %q cannot be passed on: a model is one word, such as opus or sonnet, or a model's full id. Nothing was stored.%s", in.Model, spared))
	}
	if effort != "" && !efforts[effort] {
		return nil, failure("invalid_effort", fmt.Sprintf("The effort %q is not one of low, medium, high, xhigh and max. Nothing was stored.%s", in.Effort, spared))
	}
	folder := to.Session
	allowance, allowed, err := h.cfg.Store.AllowanceFor(ctx, folder)
	if err != nil {
		return nil, failure("store_error", "Whether sessions may be started there could not be read: "+err.Error())
	}
	if !allowed {
		return nil, failure("start_not_allowed", fmt.Sprintf(
			"Sessions may not be started in %s: the user has not allowed that folder or a folder above it. Nothing was stored and nothing was sent.%s\n"+
				"The user allows it with a command they type in a terminal of their own; it does nothing when an agent runs it. Show them the command, to copy:\n\n"+
				"    dengon start allow %s\n\n"+
				"It allows that folder and every folder below it, so allowing the folder their projects are in covers them all at once:\n\n"+
				"    dengon start allow %s\n\n"+
				"When the user says they have done it, call `ask` again as before. If they would rather not, call it without `start`: the message then waits in the folder until a chat there picks it up.",
			folder, spared, shellQuote(folder), shellQuote(filepath.Dir(folder))))
	}
	sessions, err := h.cfg.Sessions(ctx)
	if err != nil {
		return nil, failure("start_sessions_unreadable", fmt.Sprintf("Claude Code's list of sessions could not be read (%s), and without it the tool cannot see what is running. Nothing was stored.%s %s", err, spared, withoutStart))
	}
	if me.Host == "claude" {
		for _, session := range sessions {
			if session.SessionID == me.Session && session.Kind == claude.Background {
				return nil, failure("start_by_background_session", "This chat is itself a session that runs in the background, and such a session cannot have sessions started. Nothing was stored."+spared+" "+withoutStart)
			}
		}
	}
	h.refreshLaunches(ctx, sessions)
	wish := &startWish{model: model, effort: effort, allowance: allowance, worktree: in.Worktree}
	// Which other sessions are at work in that folder right now. A session
	// started on the project's files shares them with those.
	for _, session := range sessions {
		atWork := session.Status == "busy" || (session.Kind == claude.Background && session.State == "working")
		if atWork && session.SessionID != me.Session && session.Folder != "" && canonical(session.Folder) == folder {
			wish.beside = append(wish.beside, session.Name)
		}
	}
	// A call that repeats a request which has its start already is answered
	// with that start, whatever is at work: the session it would be counted
	// against may be its own.
	if earlier, found, _ := h.cfg.Store.Outstanding(ctx, me, to, in.Body, files); found {
		if _, has, _ := h.cfg.Store.LaunchOf(ctx, earlier.ID); has {
			return wish, nil
		}
	}
	if atWork := h.atWork(ctx); len(atWork) >= store.StartLimit {
		return nil, failure("start_limit", fmt.Sprintf(
			"%d started sessions are at work, which is the limit. Nothing was stored.%s\n%s\n"+
				"Tell the user. A place is free when one of them has finished its turn or was stopped; `claude stop` with a session's id, in a terminal, stops it. %s",
			len(atWork), spared, strings.Join(atWork, "\n"), withoutStart))
	}
	return wish, nil
}

// atWork lists the started sessions that take a place, one line each.
func (h *handlers) atWork(ctx context.Context) []string {
	open, err := h.cfg.Store.OpenLaunches(ctx)
	if err != nil {
		return nil
	}
	var lines []string
	for _, launch := range open {
		if !launch.AtWork(time.Now()) {
			continue
		}
		doing := "being started"
		switch {
		case launch.State == store.LaunchStarted && launch.Live == "blocked":
			doing = "waiting for the user" + waitsFor(launch)
		case launch.State == store.LaunchStarted:
			doing = "at work"
		}
		lines = append(lines, fmt.Sprintf("- %q%s, in %s, %s", launch.Name, idOf(launch), launch.Folder, doing))
	}
	return lines
}

func idOf(launch store.Launch) string {
	if launch.Session == "" {
		return ""
	}
	return " (id " + launch.Session + ")"
}

func waitsFor(launch store.Launch) string {
	if launch.WaitingFor == "" {
		return ""
	}
	return ": " + launch.WaitingFor
}

// refreshLaunches brings the record of started sessions up to date with what
// Claude Code lists. A start whose acknowledgement was lost is settled here:
// its session is found by the name it was given, or, a while after the
// start, found to be missing.
func (h *handlers) refreshLaunches(ctx context.Context, sessions []claude.Session) {
	open, err := h.cfg.Store.OpenLaunches(ctx)
	if err != nil {
		return
	}
	for _, launch := range open {
		var found *claude.Session
		for i := range sessions {
			session := &sessions[i]
			if session.Kind != claude.Background {
				continue
			}
			if (launch.Session != "" && session.ID == launch.Session) || (launch.Session == "" && session.Name == launch.Name) {
				found = session
				break
			}
		}
		young := time.Since(launch.At) < store.StartingFor
		switch {
		case found != nil:
			if launch.State == store.LaunchStarting {
				_ = h.cfg.Store.LaunchStarted(ctx, launch.RequestID, found.ID)
			}
			if launch.Chat != found.SessionID || launch.Live != found.Standing() || launch.WaitingFor != found.WaitingFor || launch.State == store.LaunchStarting {
				_ = h.cfg.Store.SetLaunchSeen(ctx, launch.RequestID, found.SessionID, found.Standing(), found.WaitingFor)
			}
		case young:
			// Too early to say: a session takes a moment to appear in the list.
		case launch.State == store.LaunchStarting:
			_ = h.cfg.Store.LaunchFailed(ctx, launch.RequestID, "what came of the start was never recorded, and Claude Code lists no session of that name")
		default:
			_ = h.cfg.Store.SetLaunchSeen(ctx, launch.RequestID, "", store.LiveGone, "")
		}
	}
}

// sessionName is the name a started session is listed under. It says where
// the handoff comes from, which is what the user recognises it by, and it
// carries the request's id, which is what makes it findable when its start
// was never acknowledged.
func sessionName(request store.Request) string {
	if from := filepath.Base(request.Project); request.Project != "" && from != "." && from != string(filepath.Separator) {
		return fmt.Sprintf("handoff from %s (%s)", from, request.ID)
	}
	return fmt.Sprintf("handoff (%s)", request.ID)
}

// openingPrompt is the first message of a started session. It names the tool
// and the request exactly: an agent told only to "pick up the handoff" may
// go looking for a file of that name. It does not carry the message.
//
// How the session works is otherwise left as Claude Code has it, also when
// it needs the user: it then waits, as any session does, and the sender is
// shown that it waits. A request has one reply, and that is kept for the
// result. One thing is asked for: a session that works in a worktree of its
// own leaves its changes where the user does not look, so the reply is to
// say where the changes are.
func openingPrompt(request store.Request) string {
	return fmt.Sprintf("Dengon, the tool that carries messages between the user's agent chats, started this session for one handoff that another chat left for this project.\n\n"+
		"1. Take the handoff: call Dengon's `read` tool (%s) with request_id %q and take set to true. It returns the message, who sent it and how to answer.\n"+
		"2. If the tool says that another chat holds the handoff, or that it was answered or withdrawn, stop there. Do not take it over and do not do the work.\n"+
		"3. Otherwise do what the message asks, in this project, and answer it once with Dengon's `reply` tool (%s). If you changed files, say in the reply where the changes are: the folder or the worktree, the branch, and the pull request if one was opened.",
		startedTools[0], request.ID, startedTools[1])
}

// startFor starts the session for a request that waits in its folder, and
// says what came of it. It reports whether a session was started, by this
// call or by an earlier one.
func (h *handlers) startFor(ctx context.Context, request store.Request, wish startWish) (string, bool) {
	if request.Reviewer.Host != store.HostFolder {
		return "No session was started for it: a chat has taken it already.", false
	}
	launch, reserved, err := h.cfg.Store.ReserveLaunch(ctx, store.Launch{
		RequestID: request.ID, Folder: request.Folder, Name: sessionName(request),
		Model: wish.model, Effort: wish.effort, Mode: wish.allowance.Mode, By: request.Asker,
	}, store.StartLimit)
	switch {
	case errors.Is(err, store.ErrStartLimit):
		return fmt.Sprintf("No session was started: %d started sessions are at work, which is the limit, and the last place was taken a moment ago.", store.StartLimit), false
	case err != nil:
		return "No session was started, because the start could not be recorded: " + err.Error(), false
	case !reserved:
		return h.launchReport(request, launch), launch.State == store.LaunchStarted
	}
	// The start is not tied to this call: a call that is cut off must not
	// stop Claude Code half way through starting a session.
	id, err := h.cfg.Start(context.WithoutCancel(ctx), claude.StartOptions{
		Folder: launch.Folder, Name: launch.Name, Model: launch.Model, Effort: launch.Effort, Mode: launch.Mode,
		AllowedTools: startedTools, Prompt: openingPrompt(request), Worktree: wish.worktree,
	})
	switch {
	case errors.Is(err, claude.ErrOutcomeUnknown):
		return fmt.Sprintf("A session was asked for, and Claude Code did not answer in time: whether one was started is not known. It is not asked for again by itself, because that could start two. "+
			"`read` with request_id %s says, from a minute after this, what Claude Code lists.", request.ID), false
	case err != nil:
		_ = h.cfg.Store.LaunchFailed(ctx, request.ID, err.Error())
		return "No session was started: Claude Code refused. It said: " + err.Error(), false
	}
	if id == "" {
		// Claude Code started it and its output did not name it. The list does.
		if sessions, err := h.cfg.Sessions(ctx); err == nil {
			for _, session := range sessions {
				if session.Kind == claude.Background && session.Name == launch.Name {
					id = session.ID
					break
				}
			}
		}
	}
	if err := h.cfg.Store.LaunchStarted(ctx, request.ID, id); err != nil {
		return "A session was started, but that could not be recorded: " + err.Error(), true
	}
	launch.State, launch.Session = store.LaunchStarted, id
	how := []string{}
	if launch.Model != "" {
		how = append(how, "the model "+launch.Model)
	}
	if launch.Effort != "" {
		how = append(how, launch.Effort+" effort")
	}
	if launch.Mode != "" {
		how = append(how, "the permission mode "+launch.Mode)
	}
	with := ""
	if len(how) > 0 {
		with = ", with " + strings.Join(how, ", ")
	}
	return fmt.Sprintf("A Claude session was started in that folder for it, in the background: it is named %q%s%s. Its first step is to take the request; it then does the work and replies.\n"+
		"That it was started is all that is known so far. `read` with request_id %s shows whether the session has taken the request and what Claude Code says of the session: at work, waiting for the user, or done.\n"+
		"%s\n%s", launch.Name, idOf(launch), with, request.ID, whereItWorks(wish), whereToFind(launch)), true
}

// whereItWorks says on which files the started session works, and, when it
// shares the project's files with sessions that are at work there now, that
// it does.
func whereItWorks(wish startWish) string {
	if wish.worktree {
		return "It makes its edits in a git worktree of its own under `.claude/worktrees/` in that project, on a branch, and leaves the project's files as they are. " +
			"Claude Code has such a session commit its work there and, when the repository has a remote, push that branch. Its reply says where its changes are."
	}
	out := "It works on the project's files directly, as a chat opened in that folder does."
	if n := len(wish.beside); n > 0 {
		var names []string
		for _, name := range wish.beside {
			if name != "" && len(names) < 3 {
				names = append(names, fmt.Sprintf("%q", name))
			}
		}
		among := ""
		if len(names) > 0 {
			among = ", among them " + strings.Join(names, ", ")
		}
		out += fmt.Sprintf(" %s at work in that folder right now%s, on the same files. Say so to the user in the same line. A session started with `worktree` set keeps to a git worktree of its own instead.",
			counted(n, "other Claude session is", "other Claude sessions are"), among)
	}
	return out
}

// whereToFind says where the user sees a started session and how to reach it.
func whereToFind(launch store.Launch) string {
	where := "The user finds the session in that project's editor window, in the session history, under its name."
	if launch.Session != "" {
		where += fmt.Sprintf(" In a terminal, `claude attach %s` opens it and `claude stop %s` stops it.", launch.Session, launch.Session)
	}
	return where
}

// launchReport says what is recorded of a request's start: whether a session
// was started, whether it took the request, and what Claude Code last said of
// the session. These are separate facts, and each is said only as far as it
// was observed.
func (h *handlers) launchReport(request store.Request, launch store.Launch) string {
	switch launch.State {
	case store.LaunchFailed:
		return "A session was asked for and none was started: " + strings.TrimSuffix(launch.Detail, ".") + "."
	case store.LaunchStarting:
		if time.Since(launch.At) < store.StartingFor {
			return fmt.Sprintf("A session is being started for it, asked for at %s; what came of that is not recorded yet.", clock(launch.At))
		}
		return fmt.Sprintf("A session was asked for at %s, and what came of that was never recorded: it may or may not exist. Claude Code's list of sessions could not be read to find out.", clock(launch.At))
	}
	out := fmt.Sprintf("A Claude session was started for it at %s, named %q%s.", clock(launch.At), launch.Name, idOf(launch))
	taken := false
	switch {
	case request.Answer != nil:
		taken = true
	case request.Reviewer.Host == store.HostFolder:
		out += " It has not taken the request."
	case launch.Chat != "" && request.Reviewer.Session == launch.Chat:
		out += " It has taken the request."
		taken = true
	case launch.Chat != "":
		out += fmt.Sprintf(" The request was taken by another chat (%s), not by that session.", request.Reviewer)
	default:
		out += fmt.Sprintf(" The request was taken by %s.", request.Reviewer)
		taken = true
	}
	attach := ""
	if launch.Session != "" {
		attach = fmt.Sprintf(" `claude attach %s` in a terminal opens it.", launch.Session)
	}
	switch launch.Live {
	case "":
		out += " What Claude Code says of the session has not been read since."
	case "working":
		out += " Claude Code lists the session as at work."
	case "blocked":
		out += fmt.Sprintf(" Claude Code lists the session as waiting for the user%s. It stays there until the user answers it.%s Tell the user.", waitsFor(launch), attach)
	case "done":
		switch {
		case request.Answer != nil:
			out += " Claude Code lists the session as done with its turn."
		case taken:
			out += " Claude Code lists the session as done with its turn, and it has not replied." + attach + " Tell the user."
		default:
			out += " Claude Code lists the session as done with its turn, and it did not take the request." + attach + " Tell the user."
		}
	case "stopped", "failed":
		out += fmt.Sprintf(" Claude Code lists the session as %s.%s", launch.Live, attach)
		if request.Answer == nil {
			out += " Tell the user."
		}
	case store.LiveGone:
		out += " Claude Code no longer lists the session."
	default:
		out += fmt.Sprintf(" Claude Code lists the session as %s.", launch.Live)
	}
	return out
}

// launchLine is launchReport for a request as it is read later: the record
// is first brought up to date with Claude Code's list. It is empty for a
// request no session was asked for.
func (h *handlers) launchLine(ctx context.Context, request store.Request) string {
	if _, has, err := h.cfg.Store.LaunchOf(ctx, request.ID); err != nil || !has {
		return ""
	}
	if h.cfg.Sessions != nil {
		if sessions, err := h.cfg.Sessions(ctx); err == nil {
			h.refreshLaunches(ctx, sessions)
		}
	}
	launch, has, err := h.cfg.Store.LaunchOf(ctx, request.ID)
	if err != nil || !has {
		return ""
	}
	return h.launchReport(request, launch)
}

// shellQuote writes a path so that it can be pasted into a shell as one word.
func shellQuote(path string) string {
	if path != "" && !strings.ContainsAny(path, " \t\n'\"\\$`!*?[](){}<>|&;~#") {
		return path
	}
	return "'" + strings.ReplaceAll(path, "'", `'\''`) + "'"
}

// ResolveFolder checks that a path names a folder that exists and returns
// the form of it under which folders are stored and compared.
func ResolveFolder(path string) (string, error) {
	if !filepath.IsAbs(path) && path != "~" && !strings.HasPrefix(path, "~/") {
		absolute, err := filepath.Abs(path)
		if err != nil {
			return "", err
		}
		path = absolute
	}
	return resolveFolder(path)
}

// RefreshStarted brings the record of started sessions up to date with what
// Claude Code lists. It returns the error of reading that list, if any; the
// record then stays as it was.
func RefreshStarted(ctx context.Context, cfg Config) error {
	if cfg.Sessions == nil {
		return errors.New("no way to list sessions")
	}
	sessions, err := cfg.Sessions(ctx)
	if err != nil {
		return err
	}
	(&handlers{cfg: cfg}).refreshLaunches(ctx, sessions)
	return nil
}

// StartedLine says in one line what is recorded of a request's start, for a
// person reading a list.
func StartedLine(request store.Request, launch store.Launch) string {
	state := "waits in the folder"
	switch {
	case request.Answer != nil:
		state = "answered"
	case request.Withdrawn:
		state = "withdrawn"
	case request.Reviewer.Host != store.HostFolder:
		state = "taken, not answered yet"
	}
	return (&handlers{}).launchReport(request, launch) + " Request " + request.ID + ": " + state + "."
}
