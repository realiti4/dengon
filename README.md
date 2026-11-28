<p align="center">
  <img src="docs/assets/logo.png" alt="Dengon: two cans joined by a string" width="140">
</p>

<h1 align="center">Dengon</h1>

<p align="center">
  <b>Ask Codex for a second opinion or hand work to another project, right from the chat you're already in.</b>
</p>

<p align="center">
  <a href="#install">Install</a> ·
  <a href="docs/guide.md">Guide</a> ·
  <a href="docs/how-it-works.md">How it works</a>
</p>

---

You have Claude Code open in one tab and Codex in another. One wrote a plan, and you want the other to check it. So you copy, paste, wait, copy, and paste back.

Dengon carries the message for you. You ask in plain words, the other chat gets the question with the files you chose, and its reply comes back to the chat that asked.

*Dengon (伝言) is Japanese for a message left for someone.*

## What it looks like

**A second opinion.** In a Claude Code chat:

> ask Codex what it thinks of this plan, and tell me what it says

Codex answers in its own chat, where you can read it. The answer is then posted back into the Claude chat by itself.

**A handoff to another project.**

> hand the API change to the project in ~/work/billing

The message waits in that folder. Whenever it suits you, in a Claude Code chat opened in `~/work/billing`:

> pick up the handoff

That chat does the work, and its reply goes back to the chat that asked.

## Install

You need Claude Code, Codex, or both.

```sh
go install github.com/realiti4/dengon/cmd/dengon@latest
dengon setup --dry-run   # shows every change first
dengon setup
```

Then reload your editor windows. If you use Codex, also trust the three Dengon hooks there (`codex`, then `/hooks`).

Downloads, Homebrew and npm are on the [install page](docs/install.md).

## Why it is different

Other tools pass messages between agents too. What Dengon adds is the combination below.

- **The other agent reads what you sent.** An attached file is copied at that moment, so the reviewer gets that version even if you keep editing.
- **You can see how far a message got.** Queued, picked up, answered. When Dengon cannot tell whether something arrived, it says so and does not send it twice.
- **The reply belongs to your question.** It comes back to the chat that asked, exactly as the other agent sent it, marked with where it came from.
- **You choose the pace.** An answer can wait until you come back to the subject, or be brought to you when it is there. An agent can send only a few requests on its own before it needs you.
- **It runs on your computer.** No account and no hosted relay.
- **Setup shows its work.** You can preview every change, and remove the editor integrations later.

## Where it stands

Dengon is young. It is used every day with the Claude Code and Codex extensions for VS Code, on Linux and on Windows through WSL 2. On macOS the automated tests pass, and it has not been tried in the editors there yet. It works between chats on one computer.

Everything it stores stays on your machine. [What it keeps and what it reads](docs/privacy.md) says exactly what.

## Licence

MIT. See [LICENSE](LICENSE).
