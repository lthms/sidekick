# Sidekick

<p align="center"><img src="sophie.png" alt="Turn Claude into your own sidekick" width="300px"></p>

Drive Claude Code from your editor. Sidekick is a small daemon that bridges
your editor and a `claude` session: you keep writing code, leave a request as a
comment, and Claude answers in place.

## Getting Started

```sh
go build -o sidekick .
./sidekick --port 8000   # or SIDEKICK_PORT
```

Each session is bootstrapped with a slash command that ships as a Claude Code
plugin, so install the marketplace once:

```
/plugin marketplace add lthms/sidekick
/plugin install emacs@sidekick    # or nvim@sidekick
```

Without it, `claude` never attaches to the daemon and `REQ:` comments are
silently ignored.

### Neovim

Install the Neovim plugin provided in this repository. For instance, with
[lazy.nvim](https://github.com/folke/lazy.nvim):

```lua
{
    "lthms/sidekick",
    lazy = false,
    opts = {},
}
```

After leaving a comment starting with `REQ:`, you can use `:SidekickNotify` to
nudge the background Claude session to read it. Sidekick exposes a MCP server
allowing it to interact with your editor (opening, reading, writing buffers,
etc.).

### Emacs

Install `emacs@sidekick` (see above), load the Emacs plugin (see
`emacs/sidekick.el`), then run `M-x sidekick-setup`.

After leaving a comment starting with `REQ:`, you can use `M-x sidekick-notify`
to nudge the background Claude session to read it. Sidekick exposes the same
MCP server, plus a few Emacs-native tools (`xref`-based definition/reference
lookup and buffer diagnostics).

#### Mistral Vibe

Set `sidekick-agent` to `vibe` to run [Mistral
Vibe](https://github.com/mistralai/mistral-vibe) instead of Claude Code:

```elisp
(setq sidekick-agent 'vibe)
```

Or pick the agent of one session with `C-u M-x sidekick-setup` (`C-u s` in
`sidekick-command-map`), which asks for `claude` or `vibe`. `sidekick-reset`
and `sidekick-resume` keep the agent of the session they replace.

Sidekick then drives `vibe-acp`, Vibe's Agent Client Protocol server, and
hands it the sidekick MCP server for the session, so neither the
`emacs@sidekick` plugin nor any change to `~/.vibe` is needed. `sidekick-notify`
and `sidekick-prompt` become Vibe turns (queued while one runs),
`sidekick-interrupt` cancels the running turn, and `sidekick-resume` picks
among the project's past Vibe sessions. The conversation renders in a
`*vibe:NAME*` buffer.

Vibe's calls to the sidekick tools are always allowed. For its own tools
(shell, file writes, ...) that its approval policy does not already allow,
`sidekick-vibe-permission` decides: `ask` (the default) asks in the
minibuffer, `allow` allows and `deny` rejects them.

#### Optional dependencies

`sidekick.el` needs no other package, but some tools use what your Emacs
already has when it is there:

- `rename_symbol` and `code_actions` (rename, quick fixes, organize imports,
  extract/inline refactorings) go through the language server, so they need
  [eglot](https://github.com/joaotavora/eglot) (built in since Emacs 29) or
  [lsp-mode](https://github.com/emacs-lsp/lsp-mode) managing the buffer, and
  the language server itself (e.g. `clangd`, `gopls`). Without them, both
  tools report that no LSP client manages the buffer, and Claude edits by
  hand instead.
- `find_definition` and `find_references` use the buffer's `xref` backend:
  eglot or lsp-mode when active, otherwise whatever backend the major mode
  provides, such as etags.
- Buffer diagnostics come from Flymake or
  [Flycheck](https://www.flycheck.org), whichever is active.

Edits made by these tools are left unsaved. With eglot, your
`eglot-confirm-server-edits` setting decides whether you review a rename or a
code action before it is applied.
