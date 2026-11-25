// Package codex is the adapter for the Codex side. Everything here goes
// through Codex's own documented routes: the `codex queue` command to hand a
// message to an existing chat. Nothing reads Codex's private files.
package codex

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"time"
)

// Queue hands a message to an existing Codex chat with `codex queue`.
//
// The line it returns is Codex's enqueue receipt. It means Codex accepted the
// message, and nothing more: a chat that is not open in the editor accepts
// messages too and runs them only once it is opened.
func Queue(ctx context.Context, thread, message string) (string, error) {
	binary, err := findBinary()
	if err != nil {
		return "", err
	}
	ctx, cancel := context.WithTimeout(ctx, 45*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, binary, "queue", "--thread", thread, "--message", message)
	// The codex launcher installed through npm is a script that needs `node`
	// from the same folder. An editor's environment often lacks the shell
	// setup that puts it on the PATH, so the folder is added here.
	cmd.Env = append(os.Environ(), "PATH="+filepath.Dir(binary)+string(os.PathListSeparator)+os.Getenv("PATH"))
	output, err := cmd.CombinedOutput()
	text := strings.TrimSpace(string(output))
	if err != nil {
		if ctx.Err() != nil {
			return "", errors.New("codex queue did not finish in time")
		}
		return "", fmt.Errorf("codex queue failed: %s", lastLine(text, err.Error()))
	}
	return lastLine(text, "accepted"), nil
}

// findBinary locates the codex command: an explicit override, the PATH, then
// the two places it is usually installed.
func findBinary() (string, error) {
	if override := os.Getenv("DENGON_CODEX"); override != "" {
		return override, nil
	}
	if found, err := exec.LookPath("codex"); err == nil {
		return found, nil
	}
	home, _ := os.UserHomeDir()
	for _, pattern := range []string{
		filepath.Join(home, ".nvm", "versions", "node", "*", "bin", "codex"),
		filepath.Join(home, ".vscode-server", "extensions", "openai.chatgpt-*", "bin", "*", "codex"),
		filepath.Join(home, ".vscode", "extensions", "openai.chatgpt-*", "bin", "*", "codex"),
	} {
		matches, _ := filepath.Glob(pattern)
		if len(matches) > 0 {
			sort.Strings(matches)
			return matches[len(matches)-1], nil
		}
	}
	return "", errors.New("the codex command was not found; set DENGON_CODEX to its path")
}

func lastLine(text, fallback string) string {
	lines := strings.Split(strings.TrimSpace(text), "\n")
	if last := strings.TrimSpace(lines[len(lines)-1]); last != "" {
		return last
	}
	return fallback
}
