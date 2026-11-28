<h1 align="center">
  <img src="docs/assets/logo.png" alt="Dengon" width="440">
</h1>

<p align="center">
  <b>Message other coding agents and ask for their opinion, right from the chat you're already in.</b>
</p>

<p align="center">
  <a href="#install">Install</a> ·
  <a href="#what-it-looks-like">Examples</a> ·
  <a href="#how-it-works">How it works</a> ·
  <a href="docs/guide.md">Guide</a>
</p>

---

You have Claude Code open in one tab and Codex in another. One wrote a plan, and you want the other to check it. So you copy, paste, wait, copy, and paste back. Or the work belongs in another project, and you carry it there by hand.

Dengon carries the message for you. You ask in plain words, the other chat gets the question with the files you chose, and its reply comes back to the chat that asked.

## What it looks like

You talk to your agent as you always do.

**A second opinion.** In a Claude Code chat:

> ask Codex what it thinks of this plan, and tell me what it says

Codex answers in its own chat, where you can read it. The answer is then posted back into the Claude chat by itself.

**A message to another chat.**

> send this to the checkout chat

Your agent finds the chat by its title, sends the message there, and tells you where it went.

**A handoff to another project.**

> hand the API change to the project in ~/work/billing

The message waits in that folder. Whenever it suits you, in a Claude Code chat opened in `~/work/billing`:

> pick up the handoff

That chat does the work, and its reply goes back to the chat that asked.

**Or let Dengon start the session.**

> hand the API change to the project in ~/work/billing and start a session for it, with opus

Claude Code starts a session in that project, in the background. It takes the handoff, does the work and replies, without you opening the other project. You say once in which folders this is allowed: `dengon start allow ~/work`.

The [guide](docs/guide.md) has everything you can say.

## Install

You need Claude Code, Codex, or both.

```sh
npm install -g dengon
```

Or with Homebrew:

```sh
brew install --cask realiti4/tap/dengon
```

Then let it set itself up. The first command shows every change and makes none:

```sh
dengon setup --dry-run
dengon setup
```

Two things are left for you:

1. **Reload your editor windows**, or open new chats.
2. **If you use Codex, trust the Dengon hooks.** Run `codex`, type `/hooks`, and trust the three hooks. Codex asks a person for this. The hooks are how Dengon learns that a question reached a Codex chat, and how it gets the answer. Without them nothing comes back from Codex.

A direct download with checksums, `go install`, upgrading and removing are on the [install page](docs/install.md).

## How it works

Dengon is one small program. Your editors start it when a chat opens, and nothing of its own runs in the background.

```mermaid
sequenceDiagram
    participant A as Claude Code chat
    participant D as Dengon
    participant B as Codex chat
    A->>D: ask Codex what it thinks of this plan
    Note over D: stores the question and a copy of the files
    D->>B: the question
    B->>D: its answer
    D->>A: the answer, word for word
```

- **Every chat gets four tools.** Claude Code and Codex start Dengon as a tool server (MCP) for each chat. Your agent uses `ask`, `read`, `reply` and `who` when your words call for them.
- **One local store.** A message is written to `~/.dengon` before anything is sent. A chat that was closed finds its answers when it is opened again.
- **Each editor's own door.** A message enters a Codex chat through Codex's own queue, and three hooks tell Dengon that it arrived and what the answer was. A message enters a Claude Code chat through that chat's own inbox.
- **A project folder is an address too.** A handoff waits in a folder until a chat there takes it, or until a session is started for it.

The details are on the [how it works](docs/how-it-works.md) page. [What it keeps and what it reads](docs/privacy.md) says exactly what is stored.

## Why it is different

Other tools pass messages between agents too. What Dengon adds is the combination below.

- **The other agent reads what you sent.** An attached file is copied at that moment, so the reviewer gets that version even if you keep editing.
- **You can see how far a message got.** Queued, picked up, answered. When Dengon cannot tell whether something arrived, it says so and does not send it twice.
- **The reply belongs to your question.** It comes back to the chat that asked, exactly as the other agent sent it, marked with where it came from.
- **You choose the pace.** An answer can wait until you come back to the subject, or be brought to you when it is there. An agent can send only a few requests on its own before it needs you.
- **Setup shows its work.** You can preview every change, and remove the editor integrations later.

## Where it stands

Dengon is young and in active development. It works today with the Claude Code and Codex extensions for VS Code.

## Licence

MIT. See [LICENSE](LICENSE).
