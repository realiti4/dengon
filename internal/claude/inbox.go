// Package claude is the adapter for the Claude Code side.
//
// It does one thing: it posts a message into the inbox of the chat that
// started this process. Claude Code documents that route for a chat's own
// child processes. The address and a per-chat token are handed to the process
// in its environment. Only the shape of the message is not documented; it is
// the shape Claude Code's own tools were observed to use, and it is
// kept in this one file so that a change is a one-file fix.
//
// The package never posts into another chat's inbox.
package claude

import (
	"encoding/json"
	"errors"
)

// ErrNoInbox means this process was not given an inbox address, for example
// because it was not started by a Claude Code chat.
var ErrNoInbox = errors.New("this process was not given a chat inbox to post to")

// frames builds what is written to the inbox: an optional line proving that
// the sender belongs to the chat, then the message itself. One JSON object
// per line.
func frames(token, text string) ([]byte, error) {
	var out []byte
	appendLine := func(v any) error {
		line, err := json.Marshal(v)
		if err != nil {
			return err
		}
		out = append(out, line...)
		out = append(out, '\n')
		return nil
	}
	if token != "" {
		if err := appendLine(map[string]string{"type": "auth", "token": token}); err != nil {
			return nil, err
		}
	}
	message := map[string]any{
		"type":    "user",
		"message": map[string]string{"role": "user", "content": text},
	}
	if err := appendLine(message); err != nil {
		return nil, err
	}
	return out, nil
}
