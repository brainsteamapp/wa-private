# wa-private

A minimal WhatsApp terminal client built on [whatsmeow](https://github.com/tulir/whatsmeow).
It connects only to WhatsApp's servers and sends as little as the protocol allows.

## Install

```bash
go install github.com/brainsteamapp/wa-private@latest
```

This puts the `wa-private` binary in `$(go env GOPATH)/bin` (usually `~/go/bin`). Requires Go 1.26 or newer.

## Build & run

```bash
go build -o wa-private .
./wa-private                                  # first run shows a QR code to link as a device
./wa-private -proxy socks5://127.0.0.1:9050   # hide your IP from WhatsApp via Tor
```

After linking, a full-screen interface opens: chat list on the left, messages on the right, input at the bottom.

| Key | Action |
|---|---|
| `Tab` | switch between the chat list and the input |
| `↑`/`↓`, `j`/`k`, `Enter` | pick and open a chat |
| `Home`/`End`, `g`/`G` | jump to the top or bottom of the chat list |
| `PgUp`/`PgDn` | scroll messages |
| `Esc` | close the chat and show the system log |
| `Ctrl+C` | quit |

Commands typed in the input: `/open <number|group name>`, `/send <number|group name> <msg>`, `/groups`, `/close`, `/harden`, `/logout`, `/quit`, `/help`.

All the groups you're in appear in the chat list as soon as you connect. Chats with messages this session come first; quiet groups follow alphabetically, dimmed. Group names are kept in memory only and update live when a group is renamed. A group you leave, or that is deleted, disappears from the list. Community parent entries are left out, since they can't be messaged. `/open` and `/send` accept a group's name, or any part of it that matches only one group.

The session keys are kept in `~/.wa-private/session.db` (mode 0600). Change the location with `-data`.

## What it does for privacy

| Behaviour | Default |
|---|---|
| Read receipts (blue ticks) | never sent: `MarkRead` is never called |
| Typing / recording indicators | never sent |
| Online presence | sends `unavailable` on every connect |
| Message storage | memory only (200 per chat); nothing is written to disk |
| Chat history from phone | not requested, and any that arrives is discarded |
| Media | never downloaded automatically |
| Link previews | none: plain text only, so no URL is fetched |
| Contacts / address book | never uploaded |
| Analytics, crash reports, update checks | none |
| Logs | off; `-debug` prints to stderr only |
| Device identity | generic "Linux" desktop |

`/harden` sets these account-level settings on the server: last seen to nobody, online to match last seen,
read receipts off, profile photo/status/group-add to contacts, and calls to known numbers only.

## What it cannot hide

Be clear-eyed about this. Message *content* is end-to-end encrypted, but **Meta still sees metadata**:
- your phone number
- who you talk to, and when and how often
- your IP address (unless you use `-proxy`)
- group memberships
- your phone's own activity

Two limits come from the protocol:
- **Delivery receipts** (the grey double tick) are sent automatically, because otherwise the sender keeps retrying.
- **Your phone stays the primary device.** Whatever the official app on it collects is still collected.

Using an unofficial client is against WhatsApp's Terms of Service and **can get your number banned**.
Try it on a number you can afford to lose. If you want privacy from the server itself, Signal is the answer.
