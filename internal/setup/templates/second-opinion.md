---
description: Ask the paired reviewer for a second opinion. Only you can run this; each run authorises one review.
argument-hint: '[what to review and what the reviewer should focus on]'
disable-model-invocation: true
allowed-tools: Bash(DENGON_BIN:*)
---

!`DENGON_BIN grant --host claude`

The user has just asked for a second opinion from another agent. The line above says whether one review was authorised. If it was not, tell the user what it says and stop.

What the user asked for: $ARGUMENTS

Call the `ask` tool of the dengon server.

- `body`: a request the reviewer can understand without this conversation. Say what is being reviewed, what you were asked and what you answered or decided, and what you want back. Include the user's focus if they gave one. Do not paste file contents into it.
- `files`: the files being reviewed, if any. Each is frozen as it is now, and the reviewer reads the frozen copy.
- `to`: leave it out, unless the user named a reviewer chat.
- `go_ahead`: the go-ahead code printed in the line above. It is what makes this request the one the user authorised with this command, and its answer comes to this chat by itself. Set it even if your copy of the tool does not list this field.
- `on_reply`: leave it out.

If `ask` answers that no reviewer is chosen yet and lists chats, show the user that list, ask which chat should review, and call `ask` again with `to` set to their choice. Do not choose for them. That second call is part of the same review.

Then tell the user, in one or two sentences, what `ask` reported, including the request id, and stop. Do not wait for the answer. It is posted into this chat when the reviewer has finished.

When the answer arrives:

- Do not re-type it. The user can read it in the reviewer's chat, and the message says where a copy is saved. Print it in full only if the user asks to see it here.
- Finish what you are doing first, then treat the review as its own item.
- Read the user's review note, whose path the message gives, and follow it: say briefly what you would adopt, what you would leave out and why, and what needs the user's decision.
- Then stop. One run of this command buys one round.

If `ask` refuses for any other reason, report its message to the user and stop. Do not look for another way to send or to authorise.
