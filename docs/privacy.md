# What it keeps and what it reads

## What Dengon stores

Everything is in the folder `~/.dengon` on your computer.

| File or folder | What is in it |
|---|---|
| `dengon.db` | Every message and answer, in full; which chat sent it and which received it; each step of its delivery with its time; the names you gave to chats; for each chat, its folder and when it was last active; the folders you allowed sessions to be started in; and for each session that was started, its name, its id and how it last stood. |
| `snapshots/` | The copies of attached files, made when a message was sent. |
| `reviews/` | Each answer as a readable text file. |
| `calls.log`, `hooks.log` | A record of the tool's own activity: which tool was called, by which chat and in which project folder (its name only), how long the texts were, and why something was refused. They never hold the text of a message or the name of a chat. Each is started afresh when it passes one megabyte. |
| `review-note.md` | Your own note on how reviews should be weighed. |

Dengon sends nothing anywhere itself. A message it puts into a Claude Code or Codex chat becomes part of that chat, and is handled by that editor as anything else in the chat is.

## What it reads that is not its own

**Chat titles.** To help you recognise a chat, Dengon reads up to the last 512 KiB of a Claude Code chat's local record, which holds conversation text too, and takes the title lines from it. Nothing else of that record is kept or shown. The title can appear in what the calling agent is shown. It may be missing or out of date, and it is never used to deliver anything: delivery goes by the chat's id. For Codex chats it asks Codex itself for the titles.

**The files you attach.** Only the files your agent names when it sends a message.

**Claude Code's list of sessions.** When a session is asked for, and when you ask how a handoff with a started session is doing, Dengon runs `claude agents --json`, which lists the sessions on your computer. Of that list it keeps only what concerns the sessions it started: their id and their state.

## The window

`dengon ui` serves a page on your own computer only. Its address contains a part that is made up anew at each start, so that no other page can guess it, and the page can only read.

## Removing your data

Delete the folder `~/.dengon`. To remove single messages there is no command yet.
