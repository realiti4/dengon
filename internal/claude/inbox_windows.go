//go:build windows

package claude

import "errors"

// Post is not built for native Windows yet. There the inbox is a named pipe
// and the proof-of-sender line is required. Until then an answer is not lost:
// it stays in the store and the chat gets it with the `read` tool.
func Post(socketPath, token, text string) error {
	if socketPath == "" {
		return ErrNoInbox
	}
	return errors.New("posting into a chat is not built for native Windows yet; use the read tool")
}
