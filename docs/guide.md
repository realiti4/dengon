# Guide

You use Dengon by talking to your agent. This page lists what you can say and what happens.

## A second opinion

In a Claude Code chat:

> ask Codex what it thinks of this plan

Claude sends your question, with the files it concerns, to a Codex chat of the same project. If the project has several Codex chats, it asks you once which one should review, and remembers. Codex answers in its own chat, where you can read the answer in full.

What happens with the answer is your choice:

| You say | The answer |
|---|---|
| "ask Codex what it thinks of this" | waits. Claude opens it when you come back to the subject. |
| "ask Codex and tell me what it says" | is posted into the chat that asked, as soon as it is there. |
| "let me know when that comes back" | the same, for a question you already sent. |

A Codex chat can ask in the same way.

When an answer arrives, your agent does not repeat it. It tells you what it would take from it and what it would leave, guided by your review note: a short text file at `~/.dengon/review-note.md` that you can edit to say how you want reviews weighed.

## Sending to another chat

> send this to the checkout chat

Your agent looks at the list of chats, finds the one you mean by its title or by a name you gave it, and sends it there. If two chats fit, it asks you. It tells you which chat the message went to.

You can add "and tell me what they say", or "no answer needed" for a note.

Giving a chat a name is optional. Say "you are Frontend" in a chat, and other chats can send to "Frontend" from then on.

## Handing work to another project

> hand this to the project in ~/work/billing

The message is left for that folder and waits there. No chat receives it until you say so, in a Claude Code chat opened in that folder:

> pick up the handoff

That chat takes it, does the work and answers. The reply goes back to the chat that asked.

| You say | What happens |
|---|---|
| "is anything waiting?" | The chat lists what was left for its folder. Nothing changes. |
| "pick up the handoff" | The chat takes it. From then on it is that chat's to answer. |
| "take over the handoff" | Moves a handoff from the chat that took it to this one. The first chat can no longer answer it. |
| "withdraw that handoff" | Said in the chat that sent it: takes it back, as long as no chat has taken it. |

The chat that sent a handoff can always see where it is: waiting in the folder, taken and by which chat, answered, or withdrawn.

### Having a session started for it

> hand this to the project in ~/work/billing and start a session for it

Your agent leaves the handoff for that folder and has Claude Code start a session there, in the background. The session takes the handoff, does the work and answers, and the reply comes back to the chat that asked. You do not have to open the other project. You can name a model and an effort: "with opus, high effort".

You allow this once, in a terminal:

```sh
dengon start allow ~/work
```

That covers `~/work` and every folder below it, so the folder your projects are in is enough. Until you have allowed a folder, nothing is started there: your agent shows you the command instead. With `--mode auto` (or `acceptEdits`, `plan`, `dontAsk`, `manual`) you set the permission mode of the sessions started there; without it, each project's own setting applies.

`dengon start` shows what is allowed and what was started. `dengon start revoke <folder>` takes an allowance back.

Good to know:

- **Where the work ends up.** In a git repository, Claude Code gives a background session a git worktree of its own under `.claude/worktrees/`. Its edits are on a branch, and your working copy is not touched. The session's reply says where its changes are. To have sessions edit a project's folder itself, set `worktree.bgIsolation` to `"none"` in that project's `.claude/settings.json`.
- **Nothing is pushed.** A started session is told not to push and not to open a pull request, unless your handoff asks for it.
- **Looking in.** The session is in that project's session history, named after the project the handoff came from. In a terminal, `claude attach <id>` opens it and `claude stop <id>` stops it. Your agent is given the id.
- **When it gets stuck.** Ask how the handoff is doing. Your agent sees whether the session took the handoff, and whether it is at work, done, or waiting for you at a permission prompt.
- **Limits.** A handoff gets one session. Three started sessions can be at work at a time. A session that runs in the background cannot have further sessions started. Claude Code itself starts nothing in a folder you never opened and trusted.

## Files

When your agent attaches files, each is copied at that moment. The other agent reads that copy, so it sees what you sent even if you keep editing. A message can carry up to eight files of at most 2 MB each.

## Your go-ahead

Your agent may send three requests in ten minutes on its own. After that it needs you. In Claude Code, the command

```
/second-opinion <what to review>
```

is your explicit go-ahead for one review, and such a request does not count against the limit. Only you can run it.

## Seeing what happened

```sh
dengon ui
```

prints an address. Open it in a browser on the same computer to see the chats, every message with how far it got, and the answers. The page only shows; it changes nothing. It stops when you stop the command.

`dengon list` prints the most recent requests in the terminal.
