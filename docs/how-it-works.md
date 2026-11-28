# How it works

Dengon is one program. Your editors start it; you never run it yourself except for `dengon setup` and `dengon ui`.

## The parts

- **A tool server for each chat.** Claude Code and Codex start `dengon mcp` as a tool server. It gives the agent four tools: `ask` sends a question, a handoff or a note; `read` shows what is waiting, picks up a handoff and opens an answer; `reply` answers a message from another chat; `who` lists the chats and names this one.
- **Three hooks in Codex.** Codex runs `dengon hook codex` when a chat starts, when a prompt enters a chat, and when a turn ends. That is how Dengon knows a request has entered a Codex chat, and how it takes that chat's final message as the answer.
- **One local store.** A database in `~/.dengon` holds every message, its answer and each step of its delivery. All chats on the computer share it, and it is how they find each other's messages.

When a chat starts, the tool server tells the editor in two sentences what it is for. That is why you can say "ask Codex" or "pick up the handoff" without naming Dengon.

## How a message travels

**Into a Codex chat.** Dengon hands the message to Codex's own queue for that chat (`codex queue`). Codex puts it into the chat as a prompt, the hook reports that it arrived, and at the end of the turn the hook stores Codex's final message as the answer.

**Into a Claude Code chat.** Each Claude Code chat has an inbox that its own tools may post to. The receiving chat's own tool server finds the message in the store and posts it there. The receiving agent answers with the `reply` tool, so the answer is tied to the request it belongs to.

**To a project folder.** The message is stored for the folder and given to no chat. A Claude Code chat working in that folder sees it with `read` and takes it when you say so. Only one chat can take it; a second one is told who has it.

**To a project folder, with a session started.** When you ask for it and have allowed the folder, Dengon has Claude Code start a background session there (`claude --bg`). The session is told which request to take and nothing of what the request says. It takes the message from the store like any chat, so the message arrives once, whoever takes it. What Dengon says of the session later comes from Claude Code's own list of sessions (`claude agents --json`).

**Back to the chat that asked.** If you asked to be told, the answer is posted into the asking chat as soon as it is recorded: through the chat's inbox for Claude Code, through Codex's queue for Codex. Otherwise it waits in the store until the agent opens it.

A message is stored before anything is sent, so nothing is lost when an editor window closes. A chat that was closed finds its answers when it is opened again.

## The states of a message

| State | Meaning |
|---|---|
| stored | Written to the store. Nothing has been sent yet. |
| queued | Handed to the route into the other chat. |
| in the other chat | The other editor reported it, or it was posted into the chat's inbox. |
| waiting in the folder | Left for a project; no chat has taken it. |
| taken | A chat of that folder took it and has not answered yet. |
| answered | The answer is recorded. |
| shown | The answer was handed to the chat that asked. |
| withdrawn | The sender took it back before any chat took it. |

Posting into a chat's inbox gives no acknowledgement. If a post was started and its outcome is unknown, Dengon says "delivery uncertain" and does not post again by itself, because a message delivered twice could start the same work twice.

## Limits it keeps

- A request has one answer.
- An agent may send three requests in ten minutes without you. `/second-opinion` in Claude Code is your go-ahead for one review and does not count against that.
- A message can carry up to eight files of at most 2 MB each, copied when the message is sent.
- Sessions are started only in folders you allowed. A handoff gets one, and three are at work at most.
- A message from another chat is always marked as such. It is another agent's words, never yours, and cannot approve anything in your name.
