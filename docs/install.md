# Install

## What you need

- Claude Code, Codex, or both, with their command-line programs (`claude`, `codex`) installed. Dengon registers itself through them, and the VS Code extensions of both use the same settings.
- Linux, macOS, or Windows with WSL 2.

## Get the program

### Download

Take the file for your system from the [Releases page](https://github.com/realiti4/dengon/releases), together with `checksums.txt`. Check the download before you unpack it:

```sh
sha256sum --check --ignore-missing checksums.txt       # Linux
shasum -a 256 --check --ignore-missing checksums.txt   # macOS
tar -xzf dengon_*.tar.gz
```

To check as well which commit and which build produced the file, with GitHub's command-line program:

```sh
gh attestation verify dengon_*.tar.gz --repo realiti4/dengon
```

### With npm

```sh
npm install -g dengon
```

npm installs the program for your system as a package of its own. No script runs at install time.

### With Homebrew

```sh
brew install --cask realiti4/tap/dengon
```

### With Go

```sh
go install github.com/realiti4/dengon/cmd/dengon@latest
```

## Set it up

```sh
dengon setup --dry-run   # shows every change and makes none
dengon setup
```

Setup does six things, and says so before each:

1. Copies the program to `~/.local/bin/dengon`. The editors run that copy.
2. Writes the `/second-opinion` command for Claude Code.
3. Registers the tool with Claude Code.
4. Adds three hooks to `~/.codex/hooks.json`, keeping any hooks you have.
5. Registers the tool with Codex.
6. Creates your review note at `~/.dengon/review-note.md`.

Every file it changes is backed up first. If one of the two editors is not installed, its steps are skipped.

Two things are then yours:

- Reload your editor windows, or open new chats.
- If you use Codex: run `codex`, type `/hooks`, and trust the three Dengon hooks. Codex asks a person for this. The hooks are how Dengon learns that a question reached a Codex chat, and how it gets the answer; without them nothing comes back from Codex.

## Upgrade

Get the new program the same way you installed it, then run its setup:

```sh
npm install -g dengon@latest          # with npm
brew upgrade --cask dengon            # with Homebrew
dengon setup
```

This step matters. The editors run the copy in `~/.local/bin`, and setup is what replaces it. Afterwards reload your editor windows. Codex asks you to trust the hooks again only if they changed.

## Remove

```sh
dengon setup --remove --dry-run
dengon setup --remove
```

This takes Dengon out of both editors: the `/second-opinion` command, the two registrations, and the Dengon hooks, leaving your other hooks alone. It keeps the program and your data. To remove those too, delete `~/.local/bin/dengon` and the folder `~/.dengon`.
