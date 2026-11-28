package claude

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"time"
)

// Starting a session and listing the sessions go through Claude Code's own
// command: `claude --bg`, and `claude agents --json`, which its documentation
// gives as the supported way to read session state from outside. Nothing
// here reads a file of Claude Code's.

// Session is one session as Claude Code's list gives it.
type Session struct {
	// ID is the short id of a background session, the one `claude attach`,
	// `claude logs` and `claude stop` take. An interactive session has none.
	ID string `json:"id"`
	// SessionID is the chat's id, the one a chat's own tools are told.
	SessionID string `json:"sessionId"`
	Name      string `json:"name"`
	Folder    string `json:"cwd"`
	// Kind is "interactive" for a chat a person opened and "background" for
	// a session started to run by itself.
	Kind string `json:"kind"`
	// State is how a background session stands: "working", "blocked" (it
	// waits for the user), "done" (its last turn finished), "failed" or
	// "stopped". Status says what its process does while it is alive:
	// "busy", "waiting" or "idle". WaitingFor says what a waiting session
	// waits for, such as "permission prompt".
	State      string `json:"state"`
	Status     string `json:"status"`
	WaitingFor string `json:"waitingFor"`
}

// Standing is the one word for how a session stands: its state, in the
// words Claude Code documents for it. A session listed without a state is
// placed by what its process does.
func (s Session) Standing() string {
	if s.State != "" {
		return s.State
	}
	switch s.Status {
	case "busy":
		return "working"
	case "waiting":
		return "blocked"
	case "idle":
		return "done"
	}
	return "unknown"
}

// Background and Interactive are the kinds of session.
const (
	Background  = "background"
	Interactive = "interactive"
)

// Sessions returns the sessions Claude Code lists on this computer: the
// chats that are open, and the background sessions, also those that have
// finished.
func Sessions(ctx context.Context) ([]Session, error) {
	binary, err := findBinary()
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, binary, "agents", "--json", "--all")
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	output, err := cmd.Output()
	if err != nil {
		if ctx.Err() != nil {
			return nil, errors.New("`claude agents` did not finish in time")
		}
		return nil, fmt.Errorf("`claude agents` failed: %s", brief(stderr.String()+"\n"+string(output), err.Error()))
	}
	// The list is one JSON array. Anything printed before it is skipped.
	start := bytes.IndexByte(output, '[')
	if start < 0 {
		return nil, errors.New("`claude agents` printed no list")
	}
	var sessions []Session
	if err := json.NewDecoder(bytes.NewReader(output[start:])).Decode(&sessions); err != nil {
		return nil, fmt.Errorf("the list `claude agents` printed was not understood: %w", err)
	}
	return sessions, nil
}

// StartOptions says which session to start.
type StartOptions struct {
	// Folder is the project folder the session works in.
	Folder string
	// Name is the name the session is listed under.
	Name string
	// Model, Effort and Mode are passed on when set; left empty, the
	// project's own settings apply. Mode is the permission mode.
	Model, Effort, Mode string
	// AllowedTools are tools the session may call without asking.
	AllowedTools []string
	// Worktree says where the session makes its edits. False: in the folder
	// itself, on the project's files, as a chat a person opened there does.
	// True: in a git worktree of its own, which is Claude Code's own way for
	// a background session. It is always said, one way or the other, so that
	// the outcome does not depend on what a project's settings happen to say.
	Worktree bool
	// Prompt is the session's first message.
	Prompt string
}

// Where a background session makes its edits, as the setting Claude Code
// documents for it: its working copy, or a git worktree it moves into first.
const (
	editsInFolder   = `{"worktree":{"bgIsolation":"none"}}`
	editsInWorktree = `{"worktree":{"bgIsolation":"worktree"}}`
)

// ErrOutcomeUnknown means Claude Code was asked to start a session and did
// not answer in time. The session may or may not exist.
var ErrOutcomeUnknown = errors.New("claude was asked to start a session and did not answer in time")

var startedID = regexp.MustCompile(`backgrounded[^0-9a-f]+([0-9a-f]{8})\b`)

// Start starts a session in the background and returns the short id Claude
// Code printed for it. The command returns at once; the session then runs by
// itself.
//
// An error is a refusal, in Claude Code's own words, and no session exists;
// the one exception is ErrOutcomeUnknown. An empty id with no error means
// the command succeeded and its output did not name the session, so the
// caller finds the session in the list by its name.
func Start(ctx context.Context, opts StartOptions) (string, error) {
	binary, err := findBinary()
	if err != nil {
		return "", err
	}
	args := []string{"--bg", "--name", opts.Name}
	for _, option := range [][2]string{{"--model", opts.Model}, {"--effort", opts.Effort}, {"--permission-mode", opts.Mode}} {
		if option[1] != "" {
			args = append(args, option[0], option[1])
		}
	}
	if len(opts.AllowedTools) > 0 {
		args = append(args, "--allowedTools", strings.Join(opts.AllowedTools, ","))
	}
	isolation := editsInFolder
	if opts.Worktree {
		isolation = editsInWorktree
	}
	args = append(args, "--settings", isolation)
	// After "--" nothing is read as an option, whatever the prompt holds.
	args = append(args, "--", opts.Prompt)
	ctx, cancel := context.WithTimeout(ctx, 60*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, binary, args...)
	cmd.Dir = opts.Folder
	output, err := cmd.CombinedOutput()
	if err != nil {
		if ctx.Err() != nil {
			return "", ErrOutcomeUnknown
		}
		return "", errors.New(brief(string(output), err.Error()))
	}
	if found := startedID.FindSubmatch(output); found != nil {
		return string(found[1]), nil
	}
	return "", nil
}

// findBinary locates the claude command: an explicit override, the PATH,
// then the places it is usually installed.
func findBinary() (string, error) {
	if override := os.Getenv("DENGON_CLAUDE"); override != "" {
		return override, nil
	}
	if found, err := exec.LookPath("claude"); err == nil {
		return found, nil
	}
	if home, err := os.UserHomeDir(); err == nil {
		for _, place := range []string{
			filepath.Join(home, ".local", "bin", "claude"),
			filepath.Join(home, ".claude", "local", "claude"),
		} {
			if info, err := os.Stat(place); err == nil && !info.IsDir() {
				return place, nil
			}
		}
	}
	return "", errors.New("the claude command was not found; set DENGON_CLAUDE to its path")
}

// brief is what a command said, on one line and short enough to pass on.
func brief(output, fallback string) string {
	text := strings.Join(strings.Fields(output), " ")
	if text == "" {
		return fallback
	}
	if len(text) > 400 {
		text = text[:400] + "…"
	}
	return text
}
