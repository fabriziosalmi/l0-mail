# l0-mail

Local Gmail MCP server for AI assistants. Stdio, single Go binary, macOS only (secrets live in the login keychain).

Requirements: macOS, Go 1.26.12 or newer, the Xcode command line tools (`codesign`, `iconutil`), and ImageMagick (`brew install imagemagick`) for the icon of the app bundle.

An assistant can read and search mail, download attachments, label and archive in bulk with preview and undo, count exactly, create filters, write drafts, and group the inbox with a local metadata index. It cannot send, delete or trash mail: the server refuses those requests before they leave the process (see [Safety model](#safety-model)).

You use your own Google Cloud OAuth client. Mail goes from Gmail to your Mac and to the MCP client you connect: with a cloud model, what the assistant reads reaches that model's provider. Use a [restricted profile](#safety-model) to withhold mail that must not.

## How a request flows

```mermaid
flowchart LR
  LLM["MCP client<br/>(Claude Code, Codex, ...)"] -->|stdio| T["tools.go<br/>fixed tool surface"]
  T --> P["profile filter<br/>withheld()"]
  P --> G["Gmail client"]
  G --> R["retry.go<br/>429 / quota 403"]
  R --> GU["guard.go<br/>method+host+path allowlist<br/>label and filter body check"]
  GU -->|https| API["gmail.googleapis.com<br/>oauth2.googleapis.com"]
  K[("macOS keychain<br/>client + token")] -.-> G
  T -.-> L[("audit.log<br/>ops.jsonl<br/>drafts.jsonl")]
  T -.-> IX[("index-&lt;profile&gt;.db<br/>metadata only")]
```

The retry layer sits above the guard, so a retried request is checked again. Token refresh goes through the same guard.

## Safety model

- **No sending, by construction.** Gmail OAuth has no scope that allows drafts without allowing send, so the guarantee is enforced in `guard.go`: every HTTP request (Gmail API and token refresh) must match an allowlist of method, host and path, or it is refused before it leaves the process. Allowed: read endpoints, label create, message and thread modify, batchModify, drafts list/get/create/update (draft delete and send are not), filters list/get/create. Message and thread ids must be hex and draft ids `r<number>`, so a segment like `send` can never pass as an id. The guard also refuses a request with a different `Host` header, an opaque URL or a method-override header, because those change what Google receives. `guard_test.go` checks the send, import, insert, delete, trash and settings endpoints are blocked.
- **Request bodies.** The guard reads the body of every label change, draft and filter creation. TRASH, SPAM, DRAFT, SENT and CHAT labels never pass, nor any filter action other than adding or removing labels, so `forward` (and any action Gmail adds in future) is refused. A draft carries its text and its thread, nothing else. Unknown or repeated JSON keys are refused too. `gmail.settings.sharing`, needed to set up forwarding addresses, is never requested.
- **Scope.** `gmail.modify` and `gmail.settings.basic`. It technically allows sending; no Gmail scope separates drafts from send, which is why the guard exists. After upgrading from v0.1 (`gmail.readonly`), run `l0-mail auth` again.
- **Fixed tool surface.** `tools_test.go` pins the exact list of exposed tools and fails if any tool name mentions send, delete, trash, forward, setting or remove_filter ("filter" was allowed in v0.3 for `list_filters` and `create_filter`). `TestToolsThroughProtocol` calls every registered tool through MCP, against a fake Gmail behind the real guard, so the SDK output schema validation runs too.
- **Profiles.** `--profile full` shows everything. Any other profile comes from `config.json` and withholds mail by address, label or term:
  - `deny_addresses`: an address, or `@domain` with its subdomains, in From, To, Cc, Bcc, Reply-To, Sender, Return-Path, Delivered-To, X-Forwarded-For, X-Forwarded-To, X-Original-To or Resent-*, in display names and in attached messages too. A `+tag`, and the dots of a Gmail address, make no difference; an entry that has a tag denies that tag only. There are no wildcards.
  - `deny_labels`: the label and everything nested under it. The names are the ones `list_labels` gives (`CATEGORY_PROMOTIONS`, not Promotions); an entry that matches no label is reported on stderr and in the audit log, and `l0-mail whoami --profile <name>` shows it.
  - `deny_terms`: a term in the subject, the sender and recipient fields, the snippet, any text or HTML part, an attachment name, or the name of a label on the message. Case, line wraps and invisible characters make no difference. This catches client mail that carries no client address (alerts you send yourself, vendor reports addressed to you on a client's behalf).

  One withheld message withholds its whole thread in `search_threads` and `get_thread`, and no draft is written on that thread; `get_message` judges the single message. Under a restricted profile every message is read in full before anything about it is shown or changed, and a body or a header that cannot be read counts as withheld. `undo` checks the messages again. The same exclusions are added to every search, and a query with an unclosed group or a dangling `OR` is refused. `bulk_modify` is capped at 500 messages and refused if any of them is withheld; the filter tools are refused.

  The server refuses to start with a profile that denies nothing, has a blank or malformed entry, or a key it does not know. When `config.json` has restricted profiles, `serve` requires an explicit `--profile`.

  What a profile does not do: it does not read inside attachments (a PDF that mentions a term only in its content is not withheld), and `count_messages` counts search results without reading them, so a count can include withheld messages that Gmail search cannot exclude. A label renamed in Gmail counts after at most a minute. The profile limits this server only: see [SECURITY.md](SECURITY.md).
- **Drafts.** The draft tools reach Gmail only through the guard, and their tests run behind it. Header fields with a line break are refused, so a subject cannot smuggle in a `Bcc:`. `update_draft` only replaces drafts that l0-mail created and that nobody edited since: `~/.local/state/l0-mail/drafts.jsonl` records the message id each write produced, and Gmail gives a draft a new message id on every save. Under a restricted profile a draft is checked like received mail (every recipient field including Bcc, and `deny_terms` in subject and body), and a reply is refused when any message of the thread is withheld.
- **Downloads** go only under one of the named `download_roots`, never overwrite, and reject absolute `dest_dir`, `..`, and symlinks that leave the root, for every root. A symlink is checked before any directory is created, so a refused `dest_dir` creates nothing outside the root. Without `root`, only invoice types (PDF, FatturaPA XML/P7M) are accepted and they go to `spese`; any other `mime_types`, including `["*"]`, must name a root, so work attachments never land among the invoices by default. Files are written with mode 0600 and the macOS quarantine mark, and a file accepted as an invoice always gets the extension of its type (`invoice.pdf.command` becomes `invoice.pdf.command.pdf`).
- **Audit log** at `~/.local/state/l0-mail/audit.log`: blocked requests, retries, written files, label changes. No bodies, no tokens.
- **Ops log** at `~/.local/state/l0-mail/ops.jsonl`: for every label change, the labels each message had before, written before the change is applied. This is what `undo` uses.
- **Quota.** Gmail limits query units per minute per user (`Units per minute per user`). Requests refused for rate or quota (429, or 403 with a quota reason) are retried after 2, 5, 15 and 30 seconds, and the audit log records the reason Gmail gave.
- **Index.** `~/.local/share/l0-mail/index-<profile>.db`, mode 0600, one file per profile: a restricted profile never reads what a full sync wrote, and withheld messages are not stored in its file (a message that later gets a denied label is removed). An index built under other deny rules is refused until `l0-mail sync --profile <name> --reset` builds it again. Under a restricted profile `clusters` and `inbox_stats` need a complete first sync and replay the latest Gmail changes before they answer. It holds metadata only: ids, date, sender, recipients, subject, List-Id, whether List-Unsubscribe is present, MIME type, size, labels. No bodies, no snippets. Drafts are not indexed.

## Tools

| Tool | What it does |
|---|---|
| `search_threads` | Gmail query syntax; latest message of each thread |
| `get_thread` | all messages: headers, plain-text body, attachment list |
| `get_message` | one message, same fields; `include_headers` returns every raw header |
| `list_labels` | system and user labels |
| `count_messages` | exact count for up to 20 queries (Gmail's own estimate stops at 201). Pages through the ids; exactly `in:inbox` and `in:inbox is:unread` are read from the INBOX totals in one request (full profile only). Under a restricted profile the result carries a note: see [Profiles](#safety-model) |
| `download_attachments` | PDF and FatturaPA (XML, P7M) by default, into `<root>/dest_dir`. `root` picks a named download root; it may be omitted only for invoice types, which go to `spese`. Returns `root` (the name used), `dir` (the absolute directory) and each file's absolute path |
| `create_label` | create a label (nested with `/`), returns the existing one if the name is taken |
| `modify_labels` | add/remove labels on up to 50 messages (archive = remove `INBOX`, read = remove `UNREAD`); TRASH and SPAM refused; logged with an `op_id` |
| `bulk_modify` | same change on every message matching a query, up to 5000 (500 under a restricted profile). First call: count, 10 samples, a single-use `confirm_token` valid 10 minutes. Second call with the token applies it, and is refused if the matching set or the requested change differs from the preview |
| `list_filters` | Gmail filters with criteria and actions (full profile only) |
| `create_filter` | label, archive or mark read future mail. Preview (equivalent search, existing matches, samples, token) then create with the token. Forwarding, TRASH and SPAM refused; full profile only; filters are removed by hand in Gmail |
| `create_draft` | plain-text draft; with `reply_to_message_id` it joins the thread (In-Reply-To, References, `Re:` subject, To from Reply-To or From). From is filled in by Gmail |
| `update_draft` | replace a draft l0-mail created; omitted fields keep their value. Refused for drafts written by hand or edited in Gmail since |
| `get_draft` | recipients, subject, body, thread, and whether l0-mail may still edit it |
| `list_drafts` | drafts, optionally filtered with Gmail query syntax |
| `sync_index` | updates the index: while the first sync is incomplete it fetches up to `max_messages` more (default 500, about 2 minutes), then replays Gmail history since the last sync (new, deleted, relabelled messages) |
| `clusters` | groups indexed messages by sender, domain, mailing list or subject template (numbers and ids normalised), scoped by label, unread, domain and age; count, unread, dates, 3 samples, and a Gmail query to hand to `bulk_modify` |
| `modify_cluster` | add/remove labels on exactly the messages of one cluster (same `by` and scope as `clusters`, plus its key), up to 5000 (500 restricted). Preview and apply both replay Gmail history into the index first; the apply is refused if the set changed since the preview. Needs a complete first sync. Logged with an `op_id`, reversible with `undo` |
| `inbox_stats` | inbox and unread totals, oldest unread in the inbox, inbox categories, top 20 senders; with the index coverage (window, oldest and newest message, last sync) |
| `undo` | reverses a `modify_labels` or `bulk_modify` by `op_id`: removes only the labels it added to messages that did not have them, restores only the labels it removed. Once per op; an undo cannot be undone; refused from a different profile |

## Limits

- Gmail quota, measured on one personal OAuth project (2026-11-12, metadata reads at 5 units each): 4 reads per second run with no retries, 5 per second get a few, 8 and 18 per second hit the per-minute limit constantly and end up slower than 4 because of the backoff. `l0-mail sync` reads at 4 per second (`--rate` to change it). Every tool spends the same per-user quota, so searches during a sync can be retried.
- The first sync runs at 4 messages per second: about 14,000 messages per hour. Run it from a terminal: `l0-mail sync`. It is resumable: stop it any time and run it again.
- Clusters and stats only see the index window (24 months by default, `--months` on the first sync). They are as fresh as the last `sync_index`.
- Gmail keeps history for a limited time (about a week). If the index is not synced for longer, `sync_index` asks for `l0-mail sync --reset`.
- `bulk_modify` and `create_filter` previews count up to 5000 messages.
- `bulk_modify` works on at most 5000 messages per operation; split larger sets by date.
- Confirm tokens live in memory: restarting the server invalidates them.
- No tool deletes mail, labels, filters or drafts, and none sends. Those are done by hand in Gmail.
- A draft open in Gmail with unsaved changes cannot be detected: the check only sees what Gmail has stored. Verified 2026-11-12: while the draft was open in the browser, `update_draft` was accepted, and the browser's later save replaced it. After the browser saved, `update_draft` was refused with "edited in Gmail". Close a draft in Gmail before asking an assistant to update it.
- Drafts are plain text only, without attachments. A field cannot be cleared with `update_draft` (an omitted field keeps its value): create a new draft instead.
- `undo` works until the messages are deleted by hand.

## Setup

1. In a personal Google Cloud project: enable the Gmail API, configure the OAuth consent screen (External, publishing status **In production**, so refresh tokens do not expire after 7 days), create an OAuth client of type **Desktop app** and download its JSON.
2. `make install` builds `~/Applications/l0-mail.app` (the binary, an icon and Info.plist), signs it with a Developer ID Application certificate when the keychain has one (ad hoc otherwise) and links `~/.local/bin/l0-mail` to the binary inside. `~/.local/bin` is not in the default PATH of macOS: add it, or write the full path in the commands below. `make install-notarized` also notarizes and staples the bundle, using the notarytool keychain profile `l0-notary` (`NOTARY_PROFILE=...` to change it).
3. `l0-mail auth --client ~/Downloads/client_secret_XXXX.json`. The JSON is copied into the keychain; delete the file afterwards.
   Google shows an "unverified app" warning, because the client is your own and unpublished: continue with Advanced.
4. `l0-mail whoami`
5. Optional `~/.config/l0-mail/config.json`:

```json
{
  "download_roots": {
    "spese": "/Users/you/Documents/invoices",
    "work": "/Users/you/Downloads/l0-mail"
  },
  "profiles": {
    "restricted": {
      "deny_addresses": ["client@example.com", "@client.example"],
      "deny_labels": ["Clients"],
      "deny_terms": ["clientname", "internal-project"]
    }
  }
}
```

   `spese` (Italian for expenses) is the fixed name of the root for invoices; the other names are yours. Root names are lowercase (`a-z`, `0-9`, `-`, `_`) and paths are absolute; each root directory must already exist. The older single `"download_root": "..."` still works and becomes the root `spese`; if both keys are present they must agree, otherwise the server refuses to start.

6. Register with a client, for example Claude Code:

```sh
claude mcp add l0-mail -- ~/.local/bin/l0-mail serve --profile full
```

7. Optional, for `clusters` and `inbox_stats`: `l0-mail sync` (add `--profile <name>` for a restricted index) builds the local index. It is resumable. Afterwards `sync_index` keeps it current.

8. Optional: `make install-agent` installs a launchd job that runs `l0-mail sync` every day at 07:30 (at the next wake if the Mac was asleep), so the index never falls behind Gmail's history window. Log in `~/.local/state/l0-mail/sync-agent.log`; `make uninstall-agent` removes it. The job runs the binary inside `l0-mail.app`, so System Settings > General > Login Items lists it as l0-mail, with the developer and icon of the bundle.

9. Optional: `make install-skill` links `skills/l0-mail` into `~/.claude/skills`, so every Claude Code session knows how to use the tools: the measure, preview, confirm and verify loop, the index window, and which profile each client may use.

## Development

```sh
make test      # go vet + go test -race
make install   # build l0-mail.app, sign it, install to ~/Applications, link ~/.local/bin/l0-mail
make install-notarized   # the same, notarized and stapled
go test -tags keychain -run TestKeychainRoundTrip ./...   # touches the real keychain
```

CI runs gofmt, `go vet` and `go test -race` on Linux. The keychain test needs macOS and stays local.

## License

MIT. See [LICENSE](LICENSE). To report a vulnerability, see [SECURITY.md](SECURITY.md).
