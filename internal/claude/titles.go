package claude

import (
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strings"
)

// titleTail is how much of the end of a chat's record is looked at for its
// title. Claude Code writes the title again and again as a chat goes on, so
// the end of the record has it; the whole record can be tens of megabytes.
const titleTail = 512 << 10

var (
	sessionPattern  = regexp.MustCompile(`^[0-9A-Za-z-]{8,80}$`)
	notAlphanumeric = regexp.MustCompile(`[^0-9A-Za-z]`)
)

// Title returns the title Claude Code shows on a chat's tab, or "" when it
// cannot be found.
//
// This is the one place where this program looks into a file that is Claude
// Code's own. The title of a chat is given to a tool by no documented route
// short of the Agent SDK, and a person recognises a chat by that title and by
// nothing else this program can show. So the rule against reading an editor's
// private files is kept in its purpose and bent in its letter:
//
//   - The title is shown to a person to help them recognise a chat. It is
//     never used to find a chat, to route a message or to decide anything.
//     A chat's id stays its identity.
//   - The record's format is internal to Claude Code and changes between
//     versions. Every failure here is silent and yields no title, and a list
//     without titles is what there was before.
//   - The end of the record, at most titleTail bytes, is read into memory,
//     and that part holds conversation text as well. Only the lines that
//     carry a title are parsed. Nothing else of it is kept, recorded or
//     shown, and a title further back than that is not found.
//
// The record of a chat is in Claude Code's folder for the chat's project,
// named after the project's path with every character that is not a letter
// or a digit replaced by a dash. A title the user set wins over the one
// Claude Code generated.
func Title(configDir, project, session string) string {
	if configDir == "" || project == "" || !sessionPattern.MatchString(session) {
		return ""
	}
	path := filepath.Join(configDir, "projects", notAlphanumeric.ReplaceAllString(project, "-"), session+".jsonl")
	file, err := os.Open(path)
	if err != nil {
		return ""
	}
	defer file.Close()
	info, err := file.Stat()
	if err != nil || !info.Mode().IsRegular() {
		return ""
	}
	if start := info.Size() - titleTail; start > 0 {
		if _, err := file.Seek(start, io.SeekStart); err != nil {
			return ""
		}
	}
	tail, err := io.ReadAll(io.LimitReader(file, titleTail))
	if err != nil {
		return ""
	}
	generated, set := "", ""
	for _, line := range strings.Split(string(tail), "\n") {
		// The cheap test first: most lines are long and are not titles.
		if !strings.Contains(line, `-title"`) {
			continue
		}
		var entry struct {
			Type        string `json:"type"`
			AITitle     string `json:"aiTitle"`
			CustomTitle string `json:"customTitle"`
		}
		if json.Unmarshal([]byte(line), &entry) != nil {
			continue // the first line of the tail is usually cut in half
		}
		switch entry.Type {
		case "ai-title":
			generated = strings.TrimSpace(entry.AITitle)
		case "custom-title":
			set = strings.TrimSpace(entry.CustomTitle)
		}
	}
	title := generated
	if set != "" {
		title = set
	}
	// A title is one short line. Anything else is not what was looked for.
	if len(title) > 120 || strings.ContainsAny(title, "\n\r") {
		return ""
	}
	return title
}

// ConfigDir is where Claude Code keeps its files for this user.
func ConfigDir(getenv func(string) string, home string) string {
	if dir := getenv("CLAUDE_CONFIG_DIR"); dir != "" {
		return dir
	}
	if home == "" {
		return ""
	}
	return filepath.Join(home, ".claude")
}
