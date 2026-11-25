package setup

import (
	"bytes"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// machine is a pretend home folder with pretend editor command line tools.
// The pretend tools keep real state, so a registration that was added can be
// found again, replaced, removed, or made to fail.
type machine struct {
	t     *testing.T
	home  string
	calls []string        // every editor command that was run
	have  map[string]bool // which editor tools are installed
	codex []string        // Codex's registration of the tool, nil when there is none
	fail  map[string]bool // commands that fail, by prefix, such as "codex mcp add"
	out   bytes.Buffer
}

func newMachine(t *testing.T) *machine {
	t.Helper()
	m := &machine{t: t, home: t.TempDir(), have: map[string]bool{"claude": true, "codex": true}, fail: map[string]bool{}}
	if err := os.WriteFile(filepath.Join(m.home, "dengon-built"), []byte("the program"), 0o755); err != nil {
		t.Fatal(err)
	}
	return m
}

// claudeConfig reads or writes the pretend ~/.claude.json.
func (m *machine) claudeConfig(update func(servers map[string]any)) map[string]any {
	path := filepath.Join(m.home, ".claude.json")
	doc := map[string]any{}
	if raw, err := os.ReadFile(path); err == nil {
		json.Unmarshal(raw, &doc)
	}
	servers, _ := doc["mcpServers"].(map[string]any)
	if servers == nil {
		servers = map[string]any{}
	}
	if update != nil {
		update(servers)
		doc["mcpServers"] = servers
		raw, _ := json.Marshal(doc)
		os.WriteFile(path, raw, 0o600)
	}
	return servers
}

func (m *machine) runTool(name string, args ...string) (string, error) {
	call := name + " " + strings.Join(args, " ")
	m.calls = append(m.calls, call)
	for prefix := range m.fail {
		if strings.HasPrefix(call, prefix) {
			return "the editor refused", errors.New("exit status 1: the editor refused")
		}
	}
	after := func(marker string) []string {
		for i, arg := range args {
			if arg == marker {
				return append([]string(nil), args[i+1:]...)
			}
		}
		return nil
	}
	switch {
	case strings.HasPrefix(call, "codex mcp get dengon"):
		if m.codex == nil {
			return "", errors.New("no MCP server named dengon")
		}
		raw, _ := json.Marshal(map[string]any{"name": "dengon", "enabled": true,
			"transport": map[string]any{"type": "stdio", "command": m.codex[0], "args": m.codex[1:]}})
		return string(raw), nil
	case strings.HasPrefix(call, "codex mcp add dengon -- "):
		m.codex = after("--")
	case call == "codex mcp remove dengon":
		m.codex = nil
	case strings.HasPrefix(call, "claude mcp add --scope user dengon -- "):
		words := after("--")
		m.claudeConfig(func(servers map[string]any) {
			servers["dengon"] = map[string]any{"type": "stdio", "command": words[0], "args": words[1:]}
		})
	case call == "claude mcp remove --scope user dengon":
		m.claudeConfig(func(servers map[string]any) { delete(servers, "dengon") })
	}
	return "", nil
}

// changes lists the editor commands that changed something, in order.
func (m *machine) changes() string {
	var out []string
	for _, call := range m.calls {
		if !strings.Contains(call, " mcp get ") {
			out = append(out, call)
		}
	}
	return strings.Join(out, "\n")
}

func (m *machine) run(dryRun, remove bool) error {
	m.out.Reset()
	m.calls = nil
	return Run(Options{
		Home: m.home, Source: filepath.Join(m.home, "dengon-built"), DryRun: dryRun, Remove: remove, Out: &m.out,
		LookPath: func(name string) (string, error) {
			if m.have[name] {
				return "/usr/bin/" + name, nil
			}
			return "", errors.New("not found")
		},
		Run: m.runTool,
		Now: func() time.Time { return time.Date(2026, 11, 24, 10, 0, 0, 0, time.UTC) },
	})
}

func (m *machine) hooks() map[string][]string {
	m.t.Helper()
	raw, err := os.ReadFile(PathsFor(m.home).CodexHooks)
	if err != nil {
		m.t.Fatal(err)
	}
	var doc struct {
		Hooks map[string][]struct {
			Hooks []struct {
				Command string `json:"command"`
			} `json:"hooks"`
		} `json:"hooks"`
	}
	if err := json.Unmarshal(raw, &doc); err != nil {
		m.t.Fatalf("hooks file is not valid JSON: %v\n%s", err, raw)
	}
	out := map[string][]string{}
	for event, groups := range doc.Hooks {
		for _, group := range groups {
			for _, handler := range group.Hooks {
				out[event] = append(out[event], handler.Command)
			}
		}
	}
	return out
}

func backups(t *testing.T, dir string) []string {
	t.Helper()
	found, _ := filepath.Glob(filepath.Join(dir, "*.before-dengon-*"))
	return found
}

func TestInstallOnACleanMachine(t *testing.T) {
	DefaultNote = "the default note\n"
	m := newMachine(t)
	if err := m.run(false, false); err != nil {
		t.Fatalf("%v\n%s", err, m.out.String())
	}
	paths := PathsFor(m.home)

	if data, err := os.ReadFile(paths.Binary); err != nil || string(data) != "the program" {
		t.Fatalf("the program must be copied into place: %q %v", data, err)
	}
	if info, _ := os.Stat(paths.Binary); info.Mode().Perm()&0o100 == 0 {
		t.Fatal("the installed program must be runnable")
	}
	command, _ := os.ReadFile(paths.ClaudeCmd)
	if !strings.Contains(string(command), paths.Binary+" grant --host claude") || strings.Contains(string(command), "DENGON_BIN") {
		t.Fatalf("the review command must run the installed program:\n%s", command)
	}
	if !strings.Contains(string(command), "disable-model-invocation: true") {
		t.Fatal("the review command must stay human-only")
	}
	// The go-ahead is spent only by the request that carries its code, so the
	// command's text has to tell the agent to pass it.
	if !strings.Contains(string(command), "`go_ahead`: the go-ahead code printed in the line above") {
		t.Fatalf("the review command must tell the agent to pass the go-ahead's code:\n%s", command)
	}
	// It is the only command: asking with the answer held needs none.
	if entries, _ := os.ReadDir(filepath.Dir(paths.ClaudeCmd)); len(entries) != 1 {
		t.Fatalf("one command file is installed, found %d", len(entries))
	}
	hooks := m.hooks()
	for _, event := range hookEvents {
		if len(hooks[event]) != 1 || hooks[event][0] != paths.Binary+" hook codex" {
			t.Fatalf("%s must have exactly the Dengon hook, got %v", event, hooks[event])
		}
	}
	if note, _ := os.ReadFile(filepath.Join(paths.DataDir, "review-note.md")); string(note) != "the default note\n" {
		t.Fatalf("the default review note must be written, got %q", note)
	}
	// On a clean machine there is nothing to take out first: the tool is only added.
	want := "claude mcp add --scope user dengon -- " + paths.Binary + " mcp --host claude\n" +
		"codex mcp add dengon -- " + paths.Binary + " mcp --host codex"
	if m.changes() != want {
		t.Fatalf("editor commands run:\n%s\nwant:\n%s", m.changes(), want)
	}
	report := m.out.String()
	if !strings.Contains(report, "/hooks") || !strings.Contains(report, "dengon setup --remove") {
		t.Fatalf("the report must say what is left for the human and how to unregister:\n%s", report)
	}
}

func TestInstallKeepsOtherHooksReplacesOldOnesAndBacksUp(t *testing.T) {
	m := newMachine(t)
	paths := PathsFor(m.home)
	os.MkdirAll(filepath.Dir(paths.CodexHooks), 0o755)
	existing := `{
  "description": "my own hooks",
  "hooks": {
    "Stop": [
      { "hooks": [ { "type": "command", "command": "/somewhere/else/bin/dengon hook codex", "timeout": 10 } ] },
      { "hooks": [ { "type": "command", "command": "python3 ~/my-stop-hook.py" } ] }
    ],
    "PreToolUse": [
      { "matcher": "Bash", "hooks": [ { "type": "command", "command": "my-linter", "statusMessage": "Linting" } ] }
    ]
  },
  "somethingElse": 7
}`
	os.WriteFile(paths.CodexHooks, []byte(existing), 0o644)
	os.MkdirAll(filepath.Dir(paths.ClaudeCmd), 0o755)
	os.WriteFile(paths.ClaudeCmd, []byte("an older version of the command"), 0o644)
	os.MkdirAll(paths.DataDir, 0o700)
	os.WriteFile(filepath.Join(paths.DataDir, "review-note.md"), []byte("my own note"), 0o600)

	if err := m.run(false, false); err != nil {
		t.Fatalf("%v\n%s", err, m.out.String())
	}
	hooks := m.hooks()
	if got := hooks["Stop"]; len(got) != 2 || got[0] != "python3 ~/my-stop-hook.py" || got[1] != paths.Binary+" hook codex" {
		t.Fatalf("the user's own Stop hook must stay and the old Dengon hook must be replaced, got %v", got)
	}
	if got := hooks["PreToolUse"]; len(got) != 1 || got[0] != "my-linter" {
		t.Fatalf("an unrelated hook must be untouched, got %v", got)
	}
	raw, _ := os.ReadFile(paths.CodexHooks)
	for _, kept := range []string{`"my own hooks"`, `"somethingElse": 7`, `"matcher": "Bash"`, `"statusMessage": "Linting"`} {
		if !strings.Contains(string(raw), kept) {
			t.Fatalf("fields this program does not know must be kept; missing %s in:\n%s", kept, raw)
		}
	}
	if found := backups(t, filepath.Dir(paths.CodexHooks)); len(found) != 1 {
		t.Fatalf("the old hooks file must be backed up once, found %v", found)
	} else if saved, _ := os.ReadFile(found[0]); string(saved) != existing {
		t.Fatal("the backup must hold the file exactly as it was")
	}
	if found := backups(t, filepath.Dir(paths.ClaudeCmd)); len(found) != 1 {
		t.Fatalf("the old command file must be backed up, found %v", found)
	}
	if note, _ := os.ReadFile(filepath.Join(paths.DataDir, "review-note.md")); string(note) != "my own note" {
		t.Fatalf("the user's review note must never be overwritten, got %q", note)
	}
}

// Running setup again must never cost a working installation.
func TestASecondRunLeavesAWorkingInstallationAlone(t *testing.T) {
	m := newMachine(t)
	paths := PathsFor(m.home)
	if err := m.run(false, false); err != nil {
		t.Fatal(err)
	}
	hooksBefore, _ := os.ReadFile(paths.CodexHooks)

	// On the second run the editors would refuse any change. Nothing may be asked of them.
	m.fail["claude mcp add"], m.fail["claude mcp remove"] = true, true
	m.fail["codex mcp add"], m.fail["codex mcp remove"] = true, true
	if err := m.run(false, false); err != nil {
		t.Fatalf("a second run must succeed without touching the editors: %v\n%s", err, m.out.String())
	}
	if m.changes() != "" {
		t.Fatalf("a second run must not change a registration that is already right, ran:\n%s", m.changes())
	}
	report := m.out.String()
	// The report describes what happened: nothing was written, so nothing is said to be.
	if strings.Count(report, "Unchanged:") != 6 || strings.Contains(report, "Done:") {
		t.Fatalf("all six steps must be reported as unchanged:\n%s", report)
	}
	for _, claim := range []string{"backed up first", "Copy the program", "Write the", "Add the three"} {
		if strings.Contains(report, claim) {
			t.Fatalf("a second run changes nothing, so its report must not say %q:\n%s", claim, report)
		}
	}
	// And it asks nothing of the human that this run did not make necessary.
	if strings.Contains(report, "Approve the hooks") || !strings.Contains(report, "Nothing is left for you to do") {
		t.Fatalf("with nothing changed, the human must not be sent to approve hooks again:\n%s", report)
	}
	// The same holds for the plan a dry run prints.
	if err := m.run(true, false); err != nil || strings.Contains(m.out.String(), "backed up first") {
		t.Fatalf("a dry run on an installed machine must not announce changes: %v\n%s", err, m.out.String())
	}

	// A new build of the program is installed over the old one. That needs a
	// reload, and no new approval, because the hooks did not change.
	os.WriteFile(filepath.Join(m.home, "dengon-built"), []byte("the program, version two"), 0o755)
	if err := m.run(false, false); err != nil {
		t.Fatal(err)
	}
	report = m.out.String()
	if !strings.Contains(report, "Done: Copy the program") || strings.Count(report, "Unchanged:") != 5 {
		t.Fatalf("only the program changes when a new build is installed:\n%s", report)
	}
	if strings.Contains(report, "Approve the hooks") || !strings.Contains(report, "need no new approval") || !strings.Contains(report, "reload") {
		t.Fatalf("a new program needs a reload and no new approval:\n%s", report)
	}
	if data, _ := os.ReadFile(paths.Binary); string(data) != "the program, version two" {
		t.Fatalf("the new build must be installed, got %q", data)
	}
	if m.codex == nil || len(m.claudeConfig(nil)) != 1 {
		t.Fatal("both registrations must still be there")
	}
	if hooksAfter, _ := os.ReadFile(paths.CodexHooks); string(hooksAfter) != string(hooksBefore) {
		t.Fatal("a second run must leave the hooks file as it is")
	}
	if found := backups(t, filepath.Dir(paths.CodexHooks)); len(found) != 0 {
		t.Fatalf("a second run must make no backup, since nothing changed: %v", found)
	}
}

func TestARegistrationThatPointsElsewhereIsReplacedAndAFailureSaysWhatToRun(t *testing.T) {
	m := newMachine(t)
	paths := PathsFor(m.home)
	m.codex = []string{"/old/place/dengon", "mcp", "--host", "codex"}
	m.claudeConfig(func(servers map[string]any) {
		servers["dengon"] = map[string]any{"command": "/old/place/dengon", "args": []string{"mcp", "--host", "claude"}}
		servers["something-else"] = map[string]any{"command": "other"}
	})

	if err := m.run(false, false); err != nil {
		t.Fatalf("%v\n%s", err, m.out.String())
	}
	want := "claude mcp remove --scope user dengon\n" +
		"claude mcp add --scope user dengon -- " + paths.Binary + " mcp --host claude\n" +
		"codex mcp remove dengon\n" +
		"codex mcp add dengon -- " + paths.Binary + " mcp --host codex"
	if m.changes() != want {
		t.Fatalf("an old registration must be replaced:\n%s\nwant:\n%s", m.changes(), want)
	}
	if _, kept := m.claudeConfig(nil)["something-else"]; !kept {
		t.Fatal("the user's other servers must be untouched")
	}

	// Now the replacement fails half way: the old one is gone and the new one is refused.
	m.codex = []string{"/old/place/dengon", "mcp", "--host", "codex"}
	m.fail["codex mcp add"] = true
	err := m.run(false, false)
	report := m.out.String()
	if err == nil || !strings.Contains(report, "FAILED") {
		t.Fatalf("a registration that could not be added must be reported as failed:\n%s", report)
	}
	if !strings.Contains(report, "To add it by hand: codex mcp add dengon -- "+paths.Binary+" mcp --host codex") {
		t.Fatalf("the report must give the command to run by hand:\n%s", report)
	}
}

func TestDryRunChangesNothing(t *testing.T) {
	m := newMachine(t)
	if err := m.run(true, false); err != nil {
		t.Fatal(err)
	}
	paths := PathsFor(m.home)
	for _, path := range []string{paths.Binary, paths.ClaudeCmd, paths.CodexHooks, paths.DataDir} {
		if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("a dry run must not create %s", path)
		}
	}
	if m.changes() != "" {
		t.Fatalf("a dry run must not change anything in an editor, ran:\n%s", m.changes())
	}
	report := m.out.String()
	for _, want := range []string{"Dry run", paths.Binary, paths.CodexHooks, "claude mcp add", "codex mcp add", "without --dry-run"} {
		if !strings.Contains(report, want) {
			t.Fatalf("the dry run must describe the plan; missing %q in:\n%s", want, report)
		}
	}
}

func TestRemoveUnregistersAndKeepsEverythingElse(t *testing.T) {
	m := newMachine(t)
	paths := PathsFor(m.home)
	os.MkdirAll(filepath.Dir(paths.CodexHooks), 0o755)
	os.WriteFile(paths.CodexHooks, []byte(`{"hooks":{"Stop":[{"hooks":[{"type":"command","command":"python3 ~/my-stop-hook.py"}]}]}}`), 0o644)
	if err := m.run(false, false); err != nil {
		t.Fatal(err)
	}
	if err := m.run(false, true); err != nil {
		t.Fatalf("%v\n%s", err, m.out.String())
	}
	hooks := m.hooks()
	if len(hooks) != 1 || len(hooks["Stop"]) != 1 || hooks["Stop"][0] != "python3 ~/my-stop-hook.py" {
		t.Fatalf("after removal only the user's own hook may remain, got %v", hooks)
	}
	if _, err := os.Stat(paths.ClaudeCmd); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("the unedited command must be deleted")
	}
	if m.changes() != "claude mcp remove --scope user dengon\ncodex mcp remove dengon" {
		t.Fatalf("editor commands run on removal:\n%s", m.changes())
	}
	if m.codex != nil || len(m.claudeConfig(nil)) != 0 {
		t.Fatal("both registrations must be gone")
	}
	if _, err := os.Stat(filepath.Join(paths.DataDir, "review-note.md")); err != nil {
		t.Fatal("the user's reviews and note must be left in place")
	}
	if !strings.Contains(m.out.String(), "not a full uninstall") {
		t.Fatalf("the report must not promise more than it did:\n%s", m.out.String())
	}

	// Removing again finds nothing to do and says so, without calling the editors.
	if err := m.run(false, true); err != nil || m.changes() != "" || strings.Contains(m.out.String(), "Done:") {
		t.Fatalf("a second removal must be a no-op: %v, ran %q\n%s", err, m.changes(), m.out.String())
	}
}

// Removal must keep a command the user edited, and must not
// say "done" for an editor that refused.
func TestRemoveKeepsAnEditedCommandAndReportsARefusal(t *testing.T) {
	m := newMachine(t)
	paths := PathsFor(m.home)
	if err := m.run(false, false); err != nil {
		t.Fatal(err)
	}
	os.WriteFile(paths.ClaudeCmd, []byte("the command, with my own changes"), 0o644)
	m.fail["codex mcp remove"] = true

	err := m.run(false, true)
	report := m.out.String()
	if err == nil || !strings.Contains(report, "FAILED: Unregister the tool from Codex") {
		t.Fatalf("an editor that refused must be reported as failed:\n%s", report)
	}
	if strings.Contains(report, "Done: Unregister the tool from Codex") {
		t.Fatalf("a refused step must not be called done:\n%s", report)
	}
	if _, statErr := os.Stat(paths.ClaudeCmd); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatal("the edited command must no longer be offered")
	}
	found := backups(t, filepath.Dir(paths.ClaudeCmd))
	if len(found) != 1 {
		t.Fatalf("the edited command must be moved aside, found %v", found)
	}
	if saved, _ := os.ReadFile(found[0]); string(saved) != "the command, with my own changes" {
		t.Fatalf("the user's changes must be kept, got %q", saved)
	}
	if m.codex == nil {
		t.Fatal("the pretend Codex refused, so its registration is still there")
	}
}

func TestABrokenHooksFileIsLeftAloneAndTheRestStillInstalls(t *testing.T) {
	m := newMachine(t)
	paths := PathsFor(m.home)
	os.MkdirAll(filepath.Dir(paths.CodexHooks), 0o755)
	os.WriteFile(paths.CodexHooks, []byte("{ this is not json"), 0o644)

	err := m.run(false, false)
	if err == nil || !strings.Contains(m.out.String(), "FAILED") {
		t.Fatalf("a hooks file that cannot be read must be reported as a failure:\n%s", m.out.String())
	}
	if raw, _ := os.ReadFile(paths.CodexHooks); string(raw) != "{ this is not json" {
		t.Fatalf("a hooks file that cannot be read must not be rewritten, got %q", raw)
	}
	if _, statErr := os.Stat(paths.ClaudeCmd); statErr != nil {
		t.Fatal("the other steps must still be done")
	}
}

func TestAMissingEditorIsSkippedNotFailed(t *testing.T) {
	m := newMachine(t)
	m.have["codex"] = false
	if err := m.run(false, false); err != nil {
		t.Fatalf("a missing editor must not fail the setup: %v\n%s", err, m.out.String())
	}
	if !strings.Contains(m.out.String(), "`codex` command was not found") {
		t.Fatalf("the report must say Codex was skipped:\n%s", m.out.String())
	}
	for _, call := range m.calls {
		if strings.HasPrefix(call, "codex ") {
			t.Fatalf("no codex command may be run when codex is not installed: %s", call)
		}
	}
}

func TestOnlyThisToolsHooksAreRecognisedAsOurs(t *testing.T) {
	ours := []string{"/home/u/.local/bin/dengon hook codex", "dengon hook codex", "'/home/my user/.local/bin/dengon' hook codex"}
	theirs := []string{"my-dengon-wrapper hook codex", "/usr/bin/other hook codex", "dengon hook claude", "echo dengon hook codex done", ""}
	for _, command := range ours {
		if !isOurs(map[string]any{"command": command}) {
			t.Errorf("%q should be recognised as one of this tool's hooks", command)
		}
	}
	for _, command := range theirs {
		if isOurs(map[string]any{"command": command}) {
			t.Errorf("%q must not be taken for one of this tool's hooks", command)
		}
	}
	if got := shellQuote("/home/my user/bin/dengon"); got != "'/home/my user/bin/dengon'" {
		t.Errorf("a path with a space must be quoted, got %s", got)
	}
}

func TestABuildThatCannotBeMatchedToACommitIsSaidSo(t *testing.T) {
	m := newMachine(t)
	var out bytes.Buffer
	err := Run(Options{
		Home: m.home, Source: filepath.Join(m.home, "dengon-built"), DryRun: true, Out: &out,
		LookPath: func(string) (string, error) { return "", errors.New("not found") },
		Run:      m.runTool, Now: time.Now,
		Warning: "this copy was built with changes that were not committed",
	})
	if err != nil || !strings.HasPrefix(out.String(), "Note: this copy was built with changes that were not committed") {
		t.Fatalf("the warning must be the first thing printed: %v\n%s", err, out.String())
	}
}
