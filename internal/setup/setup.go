// Package setup installs Dengon for both editors, and removes it again.
//
// It puts the program in a stable place, registers it with Claude Code and Codex, installs
// the review command and the Codex hooks. Every file it changes is backed up
// first, and a dry run prints the plan without touching anything.
//
// Two steps stay with the human on purpose, because the editors require a
// person for them: approving the hooks in Codex, and reloading the editors.
package setup

import (
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"
)

//go:embed templates/second-opinion.md
var commandTemplate string

// commandFile is one slash command installed for Claude Code.
type commandFile struct {
	name    string // as the human types it, with the slash
	path    string
	content string
}

// claudeCommands lists the commands an installation provides. There is one:
// the go-ahead for a request whose answer wakes the asking chat. Asking with
// the answer held needs no command.
func claudeCommands(paths Paths) []commandFile {
	return []commandFile{
		{"/second-opinion", paths.ClaudeCmd, strings.ReplaceAll(commandTemplate, "DENGON_BIN", paths.Binary)},
	}
}

// hookEvents are the Codex events Dengon listens to. The command is the
// same for each, so the definition the human approves never has to change.
var hookEvents = []string{"SessionStart", "UserPromptSubmit", "Stop"}

// Options says where to install and how to talk to the editors.
type Options struct {
	// Home is the user's home folder.
	Home string
	// Source is the program to install, normally the one that is running.
	Source string
	// DryRun prints what would be done and changes nothing.
	DryRun bool
	// Remove undoes an installation instead of making one.
	Remove bool
	// Out receives the report.
	Out io.Writer
	// LookPath finds an editor's command line tool.
	LookPath func(name string) (string, error)
	// Run runs an editor's command line tool and returns its output.
	Run func(name string, args ...string) (string, error)
	// Now is the clock used for backup names.
	Now func() time.Time
	// Warning, when set, is printed before anything else. It is used to say
	// that the program being installed cannot be matched to a commit.
	Warning string
}

// step is one change. It is described before it is made.
type step struct {
	what string
	do   func() error
	// unchanged marks a step that found its target already in place.
	unchanged bool
	// hooks marks the step that writes Codex's hooks file. Only a change
	// there needs the human to approve the hooks again.
	hooks bool
}

// Paths are the places an installation touches.
type Paths struct {
	Binary       string // the installed program
	ClaudeCmd    string // the /second-opinion command for Claude Code
	CodexHooks   string // Codex's hooks file
	DataDir      string // the store, saved reviews and the review note
	hookCommand  string
	claudeServer []string
	codexServer  []string
}

// serverName is the name the tool is registered under with both editors. It
// is part of the id of every tool a chat sees.
const serverName = "dengon"

// PathsFor returns the places an installation under home touches.
func PathsFor(home string) Paths {
	binary := filepath.Join(home, ".local", "bin", "dengon")
	return Paths{
		Binary:       binary,
		ClaudeCmd:    filepath.Join(home, ".claude", "commands", "second-opinion.md"),
		CodexHooks:   filepath.Join(home, ".codex", "hooks.json"),
		DataDir:      filepath.Join(home, ".dengon"),
		hookCommand:  shellQuote(binary) + " hook codex",
		claudeServer: []string{binary, "mcp", "--host", "claude"},
		codexServer:  []string{binary, "mcp", "--host", "codex"},
	}
}

// Run installs or removes Dengon. It carries on after a failed step, so
// that one editor's problem does not block the other, and returns an error at
// the end if anything failed.
func Run(opts Options) error {
	paths := PathsFor(opts.Home)
	var steps []step
	if opts.Remove {
		steps = removal(opts, paths)
	} else {
		steps = installation(opts, paths)
	}

	verb := "Installing"
	if opts.Remove {
		verb = "Removing"
	}
	if opts.Warning != "" && !opts.Remove {
		fmt.Fprintf(opts.Out, "Note: %s\n\n", opts.Warning)
	}
	if opts.DryRun {
		fmt.Fprintf(opts.Out, "Dry run: nothing will be changed. %s Dengon would do this:\n\n", verb)
	} else {
		fmt.Fprintf(opts.Out, "%s Dengon.\n\n", verb)
	}
	failed, changed, hooksChanged := 0, 0, false
	for i, s := range steps {
		if opts.DryRun {
			fmt.Fprintf(opts.Out, "%2d. %s\n", i+1, s.what)
			continue
		}
		if s.unchanged {
			fmt.Fprintf(opts.Out, "%2d. Unchanged: %s\n", i+1, s.what)
			continue
		}
		if err := s.do(); err != nil {
			failed++
			fmt.Fprintf(opts.Out, "%2d. FAILED: %s\n    %v\n", i+1, s.what, err)
			continue
		}
		changed++
		hooksChanged = hooksChanged || s.hooks
		fmt.Fprintf(opts.Out, "%2d. Done: %s\n", i+1, s.what)
	}
	fmt.Fprintln(opts.Out)
	if opts.DryRun {
		fmt.Fprintln(opts.Out, "Run the same command without --dry-run to do it.")
		return nil
	}
	if !opts.Remove {
		fmt.Fprint(opts.Out, nextSteps(paths, changed, hooksChanged))
	} else {
		fmt.Fprintf(opts.Out, "This unregisters the tool; it is not a full uninstall. Left in place: the program at %s, and your reviews and review note in %s. Delete them by hand if you want them gone.\n", paths.Binary, paths.DataDir)
	}
	if failed > 0 {
		return fmt.Errorf("%d step(s) failed; see above", failed)
	}
	return nil
}

func installation(opts Options, paths Paths) []step {
	// Each step is described by what it will actually do. Something that is
	// already in place is reported as left alone, not as written again.
	var steps []step
	if sameContent(opts.Source, paths.Binary) {
		steps = append(steps, unchanged("The program at "+paths.Binary+" is already this version"))
	} else {
		steps = append(steps, step{
			what: "Copy the program to " + paths.Binary,
			do:   func() error { return installBinary(opts.Source, paths.Binary) },
		})
	}

	// Claude Code.
	for _, command := range claudeCommands(paths) {
		if existing, err := os.ReadFile(command.path); err == nil && string(existing) == command.content {
			steps = append(steps, unchanged("The "+command.name+" command at "+command.path+" is already current"))
			continue
		}
		steps = append(steps, step{
			what: "Write the " + command.name + " command for Claude Code to " + command.path + backupNote(command.path),
			do:   func() error { return writeWithBackup(command.path, []byte(command.content), 0o644, opts.Now()) },
		})
	}
	steps = append(steps, registerStep(opts, "Claude Code", "claude",
		func() (bool, bool) { return claudeRegistration(opts.Home, serverName, paths.claudeServer) },
		[]string{"mcp", "remove", "--scope", "user", "dengon"},
		append([]string{"mcp", "add", "--scope", "user", "dengon", "--"}, paths.claudeServer...)))

	// Codex.
	updated, mergeErr := mergeHooks(paths.CodexHooks, paths.hookCommand, true)
	if existing, err := os.ReadFile(paths.CodexHooks); mergeErr == nil && err == nil && string(existing) == string(updated) {
		steps = append(steps, unchanged("The three Dengon hooks are already in "+paths.CodexHooks))
	} else {
		steps = append(steps, step{
			what:  "Add the three Dengon hooks to " + paths.CodexHooks + ", keeping any other hooks" + backupNote(paths.CodexHooks),
			hooks: true,
			do: func() error {
				if mergeErr != nil {
					return mergeErr
				}
				return writeWithBackup(paths.CodexHooks, updated, 0o644, opts.Now())
			},
		})
	}
	steps = append(steps, registerStep(opts, "Codex", "codex",
		func() (bool, bool) { return codexRegistration(opts, serverName, paths.codexServer) },
		[]string{"mcp", "remove", "dengon"},
		append([]string{"mcp", "add", "dengon", "--"}, paths.codexServer...)))

	note := filepath.Join(paths.DataDir, "review-note.md")
	if _, err := os.Stat(note); err == nil {
		steps = append(steps, unchanged("Your review note at "+note+" is kept as it is"))
	} else {
		steps = append(steps, step{
			what: "Write the default review note to " + note,
			do:   func() error { return ensureNote(paths.DataDir) },
		})
	}
	return steps
}

// unchanged is a step that reports something already in place.
func unchanged(what string) step {
	return step{what: what, do: func() error { return nil }, unchanged: true}
}

// sameContent reports whether two files hold the same bytes.
func sameContent(a, b string) bool {
	if same, _ := sameFile(a, b); same {
		return true
	}
	dataA, errA := os.ReadFile(a)
	dataB, errB := os.ReadFile(b)
	return errA == nil && errB == nil && string(dataA) == string(dataB)
}

func removal(opts Options, paths Paths) []step {
	var steps []step
	for _, command := range claudeCommands(paths) {
		steps = append(steps, removeCommandStep(opts, command))
	}
	steps = append(steps, unregisterStep(opts, "Claude Code", "claude",
		func() (bool, bool) { return claudeRegistration(opts.Home, serverName, paths.claudeServer) },
		[]string{"mcp", "remove", "--scope", "user", "dengon"}))
	existing, readErr := os.ReadFile(paths.CodexHooks)
	without, mergeErr := mergeHooks(paths.CodexHooks, paths.hookCommand, false)
	switch {
	case errors.Is(readErr, os.ErrNotExist), readErr == nil && mergeErr == nil && string(existing) == string(without):
		steps = append(steps, unchanged("There are no Dengon hooks in "+paths.CodexHooks))
	default:
		steps = append(steps, step{
			what: "Take the Dengon hooks out of " + paths.CodexHooks + ", keeping any other hooks" + backupNote(paths.CodexHooks),
			do: func() error {
				if mergeErr != nil {
					return mergeErr
				}
				return writeWithBackup(paths.CodexHooks, without, 0o644, opts.Now())
			},
		})
	}
	steps = append(steps, unregisterStep(opts, "Codex", "codex",
		func() (bool, bool) { return codexRegistration(opts, serverName, paths.codexServer) },
		[]string{"mcp", "remove", "dengon"}))
	return steps
}

// registerStep registers the tool with one editor. A registration that is
// already exactly right is left untouched, so running setup again can never
// cost a working installation. Only one that points somewhere else is taken
// out and added again, and if that add fails the report says so and gives the
// command to run by hand.
func registerStep(opts Options, editor, tool string, state func() (present, matches bool), removeArgs, addArgs []string) step {
	if _, err := opts.LookPath(tool); err != nil {
		return step{
			what: "Skip registering with " + editor + ": the `" + tool + "` command was not found",
			do:   func() error { return nil },
		}
	}
	present, matches := state()
	command := tool + " " + strings.Join(addArgs, " ")
	switch {
	case matches:
		return unchanged(editor + " is already registered and points at this program")
	case present:
		return step{
			what: "Replace the registration with " + editor + ", which points somewhere else (" + tool + " mcp remove, then add)",
			do: func() error {
				if _, err := opts.Run(tool, removeArgs...); err != nil {
					return fmt.Errorf("the earlier registration could not be removed, so nothing was changed: %w", err)
				}
				if _, err := opts.Run(tool, addArgs...); err != nil {
					return fmt.Errorf("the earlier registration was removed and the new one could not be added: %w\n    To add it by hand: %s", err, command)
				}
				return nil
			},
		}
	}
	return step{
		what: "Register the tool with " + editor + " for all your projects (" + tool + " mcp add dengon)",
		do: func() error {
			if _, err := opts.Run(tool, addArgs...); err != nil {
				return fmt.Errorf("%w\n    To add it by hand: %s", err, command)
			}
			return nil
		},
	}
}

// unregisterStep takes the tool out of one editor, and says plainly whether
// that worked.
func unregisterStep(opts Options, editor, tool string, state func() (present, matches bool), removeArgs []string) step {
	if _, err := opts.LookPath(tool); err != nil {
		return step{
			what: "Skip unregistering from " + editor + ": the `" + tool + "` command was not found",
			do:   func() error { return nil },
		}
	}
	if present, _ := state(); !present {
		return unchanged("Nothing to unregister from " + editor + ": the tool is not registered there")
	}
	return step{
		what: "Unregister the tool from " + editor + " (" + tool + " " + strings.Join(removeArgs, " ") + ")",
		do: func() error {
			_, err := opts.Run(tool, removeArgs...)
			return err
		},
	}
}

// removeCommandStep takes away one command. A command file the user has
// edited is not deleted: it is moved aside under a backup name, so their
// changes are kept and the command stops being offered.
func removeCommandStep(opts Options, command commandFile) step {
	existing, err := os.ReadFile(command.path)
	switch {
	case errors.Is(err, os.ErrNotExist):
		return unchanged("Nothing to delete: there is no " + command.name + " command at " + command.path)
	case err == nil && string(existing) != command.content:
		backup := command.path + ".before-dengon-" + opts.Now().Format("20060102-150405")
		return step{
			what: "Move the " + command.name + " command aside to " + backup + ", because it was edited since it was installed",
			do:   func() error { return os.Rename(command.path, backup) },
		}
	}
	return step{
		what: "Delete the " + command.name + " command at " + command.path,
		do:   func() error { return removeIfPresent(command.path) },
	}
}

// claudeRegistration reads Claude Code's user-level configuration to see
// whether the tool is registered there, and whether it points at this
// program. The file is only read; changes go through the `claude` command.
func claudeRegistration(home, name string, want []string) (present, matches bool) {
	raw, err := os.ReadFile(filepath.Join(home, ".claude.json"))
	if err != nil {
		return false, false
	}
	var config struct {
		Servers map[string]struct {
			Command string   `json:"command"`
			Args    []string `json:"args"`
		} `json:"mcpServers"`
	}
	if json.Unmarshal(raw, &config) != nil {
		return false, false
	}
	entry, ok := config.Servers[name]
	if !ok {
		return false, false
	}
	return true, entry.Command == want[0] && sameWords(entry.Args, want[1:])
}

// codexRegistration asks Codex whether the tool is registered, and whether it
// points at this program.
func codexRegistration(opts Options, name string, want []string) (present, matches bool) {
	out, err := opts.Run("codex", "mcp", "get", name, "--json")
	if err != nil {
		return false, false
	}
	var config struct {
		Enabled   bool `json:"enabled"`
		Transport struct {
			Command string   `json:"command"`
			Args    []string `json:"args"`
		} `json:"transport"`
	}
	if json.Unmarshal([]byte(out), &config) != nil {
		return true, false // registered, but in a shape this program cannot read: replace it
	}
	return true, config.Enabled && config.Transport.Command == want[0] && sameWords(config.Transport.Args, want[1:])
}

func sameWords(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

// nextSteps says what is left for the human, and asks only for what this run
// made necessary. Codex ties its approval to a hook's exact definition, so
// hooks that were left as they were need no new approval.
func nextSteps(paths Paths, changed int, hooksChanged bool) string {
	usage := "In a Claude chat, in plain words:\n" +
		"  \"ask Codex what it thinks of this\"        The answer waits. Claude opens it when you come back to the subject.\n" +
		"  \"ask Codex and tell me what it says\"      Claude comes back by itself when the answer is there.\n" +
		"  \"let me know when that comes back\"        The same, for a question that was already sent.\n" +
		"  \"send this to the checkout chat\"         Sends to another chat, which Claude finds by its title or name. Add\n" +
		"                                            \"and tell me what they say\" or \"no answer needed\" as you wish.\n" +
		"  \"hand this to the project in <folder>\"   Leaves it for that project. No chat gets it until you say, in a chat\n" +
		"  \"pick up the handoff\"                    of that project, that it should take it. \"Take over the handoff\"\n" +
		"                                            moves it to another chat there; \"withdraw that handoff\" takes it back.\n" +
		"  \"...and start a session for it\"          Added to a handoff: a Claude Code session is started in that project,\n" +
		"                                            takes the handoff and replies. Allow the folder once, in a terminal:\n" +
		"                                            dengon start allow <folder>   (covers the folders below it too)\n" +
		"                                            It works on the project's files; add \"in its own worktree\" to keep it apart.\n" +
		"  \"you are Frontend\"                       Optional: said in a chat, gives it a name other chats can send to.\n" +
		"  /second-opinion <what to review> asks with your explicit go-ahead. Without it, three requests in ten minutes is the limit.\n" +
		"Your review note, which you can edit: " + filepath.Join(paths.DataDir, "review-note.md") + "\n" +
		"To unregister it again: dengon setup --remove (your reviews, your note and the program itself are kept)\n"
	switch {
	case changed == 0:
		return "Everything was already in place. Nothing is left for you to do.\n\n" + usage
	case hooksChanged:
		return "Two things are left for you, because the editors require a person for them:\n\n" +
			"  1. Approve the hooks in Codex: run `codex` in a terminal, type /hooks, and trust the three\n" +
			"     hooks that run `" + paths.hookCommand + "`.\n" +
			"  2. Reload your editor windows, or open new chats, so both editors pick up the tool.\n\n" + usage
	}
	return "One thing is left for you: reload your editor windows, or open new chats, so they run what was just installed.\n" +
		"The Codex hooks were not changed, so they need no new approval.\n\n" + usage
}

func backupNote(path string) string {
	if _, err := os.Stat(path); err == nil {
		return " (the current file is backed up first)"
	}
	return ""
}

// installBinary copies the program into place. It writes a temporary file and
// renames it, so a running copy is never left half written.
func installBinary(source, target string) error {
	if source == "" {
		return errors.New("cannot tell where the running program is")
	}
	if same, _ := sameFile(source, target); same {
		return nil
	}
	data, err := os.ReadFile(source)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
		return err
	}
	temp := target + ".new"
	if err := os.WriteFile(temp, data, 0o755); err != nil {
		return err
	}
	return os.Rename(temp, target)
}

func sameFile(a, b string) (bool, error) {
	infoA, err := os.Stat(a)
	if err != nil {
		return false, err
	}
	infoB, err := os.Stat(b)
	if err != nil {
		return false, err
	}
	return os.SameFile(infoA, infoB), nil
}

// writeWithBackup replaces a file, first copying what was there to a name
// that carries the time. A file that already has the wanted content is left
// alone, so running setup twice makes no second backup.
func writeWithBackup(path string, content []byte, mode os.FileMode, now time.Time) error {
	if existing, err := os.ReadFile(path); err == nil {
		if string(existing) == string(content) {
			return nil
		}
		backup := path + ".before-dengon-" + now.Format("20060102-150405")
		if err := os.WriteFile(backup, existing, mode); err != nil {
			return fmt.Errorf("back up %s: %w", path, err)
		}
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	return os.WriteFile(path, content, mode)
}

func removeIfPresent(path string) error {
	err := os.Remove(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	return err
}

// ensureNote writes the default review note unless the user already has one.
// The text is kept in one place, the server package; setup receives it through
// DefaultNote so the two cannot drift apart.
func ensureNote(dataDir string) error {
	path := filepath.Join(dataDir, "review-note.md")
	if _, err := os.Stat(path); err == nil {
		return nil
	}
	if err := os.MkdirAll(dataDir, 0o700); err != nil {
		return err
	}
	return os.WriteFile(path, []byte(DefaultNote), 0o600)
}

// DefaultNote is set by the program at start to the default review note.
var DefaultNote string

// mergeHooks returns the content of a Codex hooks file with Dengon's
// hooks added (install) or taken out (remove). Every other hook, and every
// field this program does not know about, is kept as it was.
func mergeHooks(path, command string, install bool) ([]byte, error) {
	document := map[string]any{}
	if raw, err := os.ReadFile(path); err == nil && len(strings.TrimSpace(string(raw))) > 0 {
		if err := json.Unmarshal(raw, &document); err != nil {
			return nil, fmt.Errorf("%s is not valid JSON, so it was left alone: %w", path, err)
		}
	} else if err != nil && !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}
	hooks, _ := document["hooks"].(map[string]any)
	if hooks == nil {
		hooks = map[string]any{}
	}
	// Take out any earlier Dengon hook, whatever path it pointed at.
	for event, value := range hooks {
		groups, _ := value.([]any)
		var keptGroups []any
		for _, g := range groups {
			group, ok := g.(map[string]any)
			if !ok {
				keptGroups = append(keptGroups, g)
				continue
			}
			handlers, _ := group["hooks"].([]any)
			var kept []any
			for _, h := range handlers {
				if handler, ok := h.(map[string]any); ok && isOurs(handler) {
					continue
				}
				kept = append(kept, h)
			}
			if len(kept) == 0 && len(handlers) > 0 {
				continue // the group held only our hook
			}
			group["hooks"] = kept
			keptGroups = append(keptGroups, group)
		}
		if len(keptGroups) == 0 {
			delete(hooks, event)
		} else {
			hooks[event] = keptGroups
		}
	}
	if install {
		for _, event := range hookEvents {
			groups, _ := hooks[event].([]any)
			hooks[event] = append(groups, map[string]any{
				"hooks": []any{map[string]any{"type": "command", "command": command, "timeout": 10}},
			})
		}
		if _, has := document["description"]; !has {
			document["description"] = "Lifecycle hooks. The `dengon hook codex` entries belong to Dengon: they report which Codex chats are in use, confirm that a review request reached a chat, and hand over the chat's final message as the answer."
		}
	}
	document["hooks"] = hooks
	out, err := json.MarshalIndent(document, "", "  ")
	if err != nil {
		return nil, err
	}
	return append(out, '\n'), nil
}

// isOurs recognises one of this tool's hooks by its command: the dengon
// program followed by "hook codex", wherever the program is installed.
func isOurs(handler map[string]any) bool {
	command, _ := handler["command"].(string)
	command = strings.TrimSpace(command)
	if !strings.HasSuffix(command, " hook codex") {
		return false
	}
	program := strings.Trim(strings.TrimSuffix(command, " hook codex"), `'"`)
	return filepath.Base(program) == "dengon"
}

// shellQuote makes a path safe to use as one word of a shell command.
func shellQuote(path string) string {
	if !strings.ContainsAny(path, " \t'\"$`\\") {
		return path
	}
	return "'" + strings.ReplaceAll(path, "'", `'\''`) + "'"
}
