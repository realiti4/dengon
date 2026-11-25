package claude

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// write puts a chat's record where Claude Code would keep it.
func write(t *testing.T, config, project, session, content string) string {
	t.Helper()
	dir := filepath.Join(config, "projects", notAlphanumeric.ReplaceAllString(project, "-"))
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, session+".jsonl")
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestATitleIsFoundAtTheEndOfAChatsRecord(t *testing.T) {
	config := t.TempDir()
	const project, session = "/home/u/php.apps/my_project", "0a1b2c3d-1111-4222-8333-444455556666"
	record := `{"type":"user","message":{"content":"a prompt that mentions \"type\":\"ai-title\" in passing"}}
{"type":"ai-title","aiTitle":"An early title","sessionId":"` + session + `"}
{"type":"assistant","message":{"content":"text"}}
{"type":"ai-title","aiTitle":"The upgrade handoff","sessionId":"` + session + `"}
{"type":"last-prompt","lastPrompt":"something else"}
`
	write(t, config, project, session, record)
	// The folder is named after the project's path, dots and underscores included.
	if _, err := os.Stat(filepath.Join(config, "projects", "-home-u-php-apps-my-project")); err != nil {
		t.Fatalf("the project folder's name is derived from its path: %v", err)
	}
	if got := Title(config, project, session); got != "The upgrade handoff" {
		t.Fatalf("the latest generated title is the title, got %q", got)
	}
	// A title the user set wins over the generated one, wherever it stands.
	write(t, config, project, session, `{"type":"custom-title","customTitle":"Billing export","sessionId":"x"}`+"\n"+record)
	if got := Title(config, project, session); got != "Billing export" {
		t.Fatalf("a title the user set wins, got %q", got)
	}
}

// The record is Claude Code's own and its format may change. Whatever is
// wrong with it, the answer is no title, never an error and never a guess.
func TestAnythingUnexpectedYieldsNoTitle(t *testing.T) {
	config := t.TempDir()
	const project = "/home/u/project"
	cases := map[string]string{
		"aaaaaaaa-no-title-lines":  `{"type":"user","message":{"content":"hello"}}` + "\n",
		"aaaaaaaa-renamed-field":   `{"type":"ai-title","title":"Renamed field"}` + "\n",
		"aaaaaaaa-not-json":        `{"type":"ai-title","aiTitle":"cut off` + "\n",
		"aaaaaaaa-too-long":        `{"type":"ai-title","aiTitle":"` + strings.Repeat("x", 200) + `"}` + "\n",
		"aaaaaaaa-several-lines":   `{"type":"ai-title","aiTitle":"one\ntwo"}` + "\n",
		"aaaaaaaa-title-is-number": `{"type":"ai-title","aiTitle":7}` + "\n",
		"aaaaaaaa-empty":           "",
	}
	for session, content := range cases {
		write(t, config, project, session, content)
		if got := Title(config, project, session); got != "" {
			t.Errorf("%s: want no title, got %q", session, got)
		}
	}
	// A record that an id with a path in it would lead to, outside the
	// project's folder. It has a title, and it must not be reached.
	if err := os.WriteFile(filepath.Join(config, "outside.jsonl"), []byte(`{"type":"ai-title","aiTitle":"Reached from outside"}`+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	for name, got := range map[string]string{
		"an id that climbs out of the folder": Title(config, project, "../../outside"),
		"a chat with no record":               Title(config, project, "aaaaaaaa-never-existed"),
		"another project":                     Title(config, "/home/u/other", "aaaaaaaa-no-title-lines"),
		"no folder for Claude Code":           Title("", project, "aaaaaaaa-no-title-lines"),
		"an id that is not an id":             Title(config, project, "../../etc/passwd"),
		"an id with a path in it":             Title(config, project, "aaaaaaaa/../../secrets"),
		"a record that is a folder":           Title(config, project, "aaaaaaaa-a-folder"),
	} {
		if got != "" {
			t.Errorf("%s: want no title, got %q", name, got)
		}
	}
}

// A record can be tens of megabytes. Only its end is read.
func TestOnlyTheEndOfALongRecordIsRead(t *testing.T) {
	config := t.TempDir()
	const project, session = "/home/u/project", "bbbbbbbb-long-record"
	filler := `{"type":"assistant","message":{"content":"` + strings.Repeat("y", 1000) + `"}}` + "\n"
	early := `{"type":"ai-title","aiTitle":"Only at the start","sessionId":"x"}` + "\n"
	// A title only at the very start of a long record is out of reach, and that is accepted.
	write(t, config, project, session, early+strings.Repeat(filler, 2*titleTail/len(filler)))
	if got := Title(config, project, session); got != "" {
		t.Fatalf("a title outside the part that is read must not be found, got %q", got)
	}
	late := `{"type":"ai-title","aiTitle":"Near the end","sessionId":"x"}` + "\n"
	write(t, config, project, session, early+strings.Repeat(filler, 2*titleTail/len(filler))+late+strings.Repeat(filler, 20))
	if got := Title(config, project, session); got != "Near the end" {
		t.Fatalf("a title near the end is found, got %q", got)
	}
}

func TestWhereClaudeCodeKeepsItsFiles(t *testing.T) {
	env := map[string]string{}
	get := func(key string) string { return env[key] }
	if got := ConfigDir(get, "/home/u"); got != "/home/u/.claude" {
		t.Fatalf("by default it is .claude in the home folder, got %q", got)
	}
	env["CLAUDE_CONFIG_DIR"] = "/elsewhere"
	if got := ConfigDir(get, "/home/u"); got != "/elsewhere" {
		t.Fatalf("the user's setting wins, got %q", got)
	}
	if got := ConfigDir(func(string) string { return "" }, ""); got != "" {
		t.Fatalf("with no home there is nowhere to look, got %q", got)
	}
}
