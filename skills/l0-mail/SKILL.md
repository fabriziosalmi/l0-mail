---
name: l0-mail
description: >-
  How to read, count, triage and clean up the user's Gmail through the l0-mail MCP server
  (tools mcp__l0-mail__*). Use whenever the request touches the mailbox: finding mail or
  invoices, counting, inbox stats and clusters, archiving or labelling in bulk, Gmail
  filters, drafts, undo. Covers the measure, preview, confirm, verify loop, and the
  limits of the local index.
---

# l0-mail

Local Gmail MCP server (repo `github.com/fabriziosalmi/l0-mail`, binary
`~/Applications/l0-mail.app`, linked from `~/.local/bin/l0-mail`). The README is the
reference for every tool; this file is how to use them well.

It cannot send, delete or trash mail, and cannot create forwarding: those requests
are refused by `guard.go` before they leave the process. Do not look for a way around
it; tell the user to do it by hand in Gmail.

## Which client may use which profile

- `--profile full`: everything. Only for clients the user trusts with the whole mailbox.
- Any other profile (in `~/.config/l0-mail/config.json`): withholds the addresses, labels and
  terms listed there. Registering l0-mail in another client, and the profile it gets, is the
  user's decision: ask first.
- Under a restricted profile a withheld message is refused, never described. Do not look for
  it another way. A count can include withheld messages (the result says so).

## Two sources of truth: index and Gmail

- `inbox_stats`, `clusters` and `modify_cluster` read the local index, which covers only
  the last 24 months and is as fresh as the last sync. Run `sync_index` first.
- `count_messages`, `search_threads` and `bulk_modify` ask Gmail and cover the whole
  mailbox.
- They can differ a lot: mail older than the index window is counted only by Gmail. Before you
  give a number, say which source it comes from. Never subtract an index count from a Gmail
  count.
- `count_messages` pages through every matching id: many queries over a large inbox take
  minutes. Exactly `in:inbox` and
  `in:inbox is:unread` are instant (INBOX totals, full profile only); any other query is
  paged, so send fewer queries and scope them (`newer_than:`, `from:`).

## The loop for any bulk change

1. Measure with `count_messages` (or `clusters` after `sync_index`). Write the predicted
   count before you look at the result.
2. Preview: call `bulk_modify` or `modify_cluster` without `confirm_token`. Show the user
   the count, the prediction, a few samples and the exact query.
3. Wait for an explicit go on that block. A go on one block does not cover the next.
4. Apply with the token within 10 minutes. The token is single use. It is refused if the
   set changed, and it is lost if the server restarts: then preview again.
5. Verify with `count_messages`: the query must now return 0 in the inbox, and the inbox
   total must have dropped by the count. Report the `op_id`, which `undo` takes.

Rules for the changes:
- Archive means `remove: ["INBOX"]`, mark as read means `remove: ["UNREAD"]`. Archive
  only unless the user asks for more. TRASH and SPAM are refused.
- One operation covers at most 5000 messages (500 under the restricted profile). Split
  larger sets by date with `after:YYYY/MM/DD` and `before:YYYY/MM/DD`, and preview each
  part.
- Gmail web counts conversations and the tools count messages. A GitHub conversation
  can hold many messages.
- When the user archives in Gmail web by hand, measure twice a few minutes apart before you
  conclude: a large archive can keep going for minutes.
- Archiving does not stop new mail. To stop it, propose a filter (`create_filter`, with
  its own preview and token) or a change at the source, such as GitHub notification
  settings or unsubscribing.

## Other tools

- Invoices: `search_threads`, then `download_attachments`. Without `root` it downloads PDF
  and FatturaPA files under the `spese` root and never overwrites.
- Any other attachment (CSV, spreadsheets, images, `mime_types: ["*"]`) needs `root`, for
  example `root: "work"`; without it the tool refuses. Never put other files in `spese`.
  The answer gives `root` and the absolute `dir`: report that path to the user.
- Drafts: `create_draft` and `update_draft` write plain text only. The user sends them.
  Close the draft in Gmail before updating it.
- Logs: `~/.local/state/l0-mail/audit.log` (blocked requests, retries, writes) and
  `ops.jsonl` (labels before each change, used by `undo`). Neither holds bodies or tokens.
- If the user ran `make install-agent`, the index of the full profile syncs every day at 07:30.
  The log is `~/.local/state/l0-mail/sync-agent.log`.
