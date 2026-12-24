# BubbleTerm

<img src="assets/bubbleterm.png" alt="BubbleTerm icon" width="128">

A keyboard-driven Messages client for Linux. BubbleTerm runs in your terminal and connects over SSH to a Mac signed in to Messages. The Mac sends and receives messages. No public server or disabled SIP required

## Setup

1. On the Mac, enable Remote Login and set up [imsg](https://github.com/openclaw/imsg) (`brew install steipete/tap/imsg`). Grant the SSH session Full Disk Access to read history. Sending and UI actions can also require Automation and Accessibility permissions. UI actions need an unlocked Messages session. Rich link previews also need `uv` and `/usr/bin/python3` on the Mac
2. From Linux, configure SSH key access to the Mac. The default SSH host is `mac`. Verify access with `ssh -o BatchMode=yes mac true`. Tailscale works for access away from home
3. From this repo, install the Mac helpers for reactions, replies, edits, and new groups. Update the helpers before using queued replies and reactions:

   ```sh
   ssh mac 'mkdir -p ~/.local/bin'
   tar -C mac -cf - . | ssh mac 'tar -C ~/.local/bin -xf -'
   ```

4. On Omarchy, install and launch BubbleTerm:

   ```sh
   mise install
   mise run install
   ```

Open **BubbleTerm** from the Omarchy app launcher or run `omarchy-launch-tui bubbleterm` to get a separate window with its own icon in `Super+Tab`. To run in your current terminal, use `bubbleterm`. For another SSH host, add `-host HOST`. For development, run `mise run chat`

## Controls

Press `?` outside text input to see all controls. Press `Esc` or `?` to close help

| Key | Action |
|---|---|
| `j` / `k`, `Enter`, `Esc` | Navigate, open, go back |
| Mouse wheel | Scroll the chat list or message history under the pointer without changing focus or selection |
| Left click | Open a chat, select a history item, or focus the composer |
| `i`, then `Enter` | Send to the address in the `To:` footer and return to history. Shift+Enter adds a line |
| `Ctrl+T` | Switch destination in merged history or while drafting a new message. Drafts stay with their original destination |
| `Ctrl+V` / `Ctrl+O` | Paste a screenshot or pick a photo or video while composing |
| `Ctrl+Z` | Recover a failed or unconfirmed send in an empty composer in the same chat |
| `r` / `R` / `e` | React, reply in a thread, or edit your iMessage |
| `/` | Search loaded chats or messages. Ctrl+J and Ctrl+K cycle matches |
| `n` / `p` / `h` | Start, pin, or hide a chat from the sidebar. Shift+H shows hidden chats |
| `o` / `q` | Load older messages / quit outside the composer |

Direct chats on one verified Mac Contacts card share a sidebar entry and history. The entry is pinned if any visible member is pinned. New messages default to the most recently active destination unless you choose another. Replies use the original chat. BubbleTerm does not switch destinations when a send fails

Ghostty supports inline photos. Enter opens a selected photo, video, or link. Pins and hidden chats are local to BubbleTerm

[MIT License](LICENSE)
