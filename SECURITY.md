# Security Policy

## Supported Versions

Only the `main` branch receives security updates.

## What l0-mail Protects Against

l0-mail gives an AI assistant access to a mailbox, and mail is untrusted input: a message can contain instructions aimed at the assistant. The server limits what a misled assistant can do.

- Every HTTP request must match an allowlist of method, host and path (`guard.go`). Sending, deleting, trashing, importing and changing forwarding are refused before the request leaves the process.
- The body of every label change and filter creation is checked: label changes only, never forwarding, TRASH or SPAM.
- Bulk changes need a preview and a single-use token, and label changes can be undone.
- Downloads stay inside the configured roots and never overwrite a file.
- The OAuth client and the token live in the macOS login keychain. The audit log and the index hold no message bodies and no tokens.

## What It Does Not Protect Against

- The OAuth scopes (`gmail.modify`, `gmail.settings.basic`) technically allow sending. The limit is enforced by this program, not by Google: whoever gets the token from your keychain is not bound by it.
- **A program that runs as you can read that token.** The keychain item is created with `/usr/bin/security`, so `security find-generic-password` returns it, normally without a prompt. An assistant with a shell can therefore go around l0-mail, its guard and its profiles. The limits hold for clients that reach your mail only through the MCP server.
- Everything the assistant reads reaches the model behind it. Use a restricted profile to withhold mail that must not. A profile does not read inside attachments, and a count can include messages it withholds.
- A confirm token proves that a preview happened, not that a person approved it. Keep your MCP client's approval prompt on for the tools that write.

## Reporting a Vulnerability

Please report security vulnerabilities privately through [GitHub Private Vulnerability Reporting](https://github.com/fabriziosalmi/l0-mail/security/advisories/new). Do not open a public issue before a fix is available.
