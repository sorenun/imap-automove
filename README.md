# imap-automove

Automatically moves newly arrived messages from one IMAP mailbox to another.

For example, if mail sent through an email alias service keeps landing in your junk folder, imap-automove can move it to your inbox as soon as it arrives.

- Detects new messages with IMAP IDLE, and checks again every minute in case one was not announced.
- Moves only unread messages, and keeps them unread.
- Stores no state on disk.
- Does not move a message again if you put it back in the source mailbox.

## Configuration

Copy [.env.example](.env.example) and fill in the values. Required values have no defaults. If a required value is missing or invalid, the program prints the reason and exits.

| Name | Required | Description |
|---|---|---|
| `IMAP_HOST`, `IMAP_PORT` | Yes | IMAP server address and port (TLS only) |
| `IMAP_USERNAME` | Yes | Login name |
| `IMAP_PASSWORD_FILE` | Yes | Path to a file that contains only the password |
| `SOURCE_MAILBOX` | Yes | Mailbox to move messages from |
| `TARGET_MAILBOX` | Yes | Mailbox to move messages to |
| `MODE` | Yes | `all`: every unread message. `domain_whitelist`: only unread messages from the listed domains |
| `DOMAIN_WHITELIST` | With `domain_whitelist` | Comma-separated domains to match against the `From` address. Matches are exact, so list subdomains separately |
| `TRUSTED_AUTH_SERVERS` | No | Comma-separated names of the servers that verify senders. If set, messages with an unverified sender are skipped in both modes. See [Forged senders](#forged-senders) |
| `CHECK_FORWARDED_DMARC` | No | `true`: also skip messages that failed DMARC at an earlier server, such as an alias service. Requires `TRUSTED_AUTH_SERVERS`. `false` (default): ignore those results. See [Forwarded messages](#forwarded-messages) |
| `LOOKBACK_MINUTES` | Yes | At startup, also check messages received within the last n minutes. If negative, only messages received after startup are moved |
| `MAX_AGE_MINUTES` | Yes | Messages older than this are never moved. Moved messages are also remembered for this long |
| `HEALTHCHECK_UP_URL` | No | URL to request about once a minute while healthy |
| `HEALTHCHECK_DOWN_URL` | No | URL to request on failure |

### Example

This moves mail from two domains out of the junk folder:

```text
IMAP_HOST=imap.example.com
IMAP_PORT=993
IMAP_USERNAME=user@example.com
IMAP_PASSWORD_FILE=imap-password
SOURCE_MAILBOX=Junk
TARGET_MAILBOX=INBOX
MODE=domain_whitelist
DOMAIN_WHITELIST=example.org,example.net
TRUSTED_AUTH_SERVERS=mx.example.com
LOOKBACK_MINUTES=60
MAX_AGE_MINUTES=1440
```

Mailbox names and the login name format depend on your mail provider. Some providers expect only the part of your address before the `@`. If your account uses two-factor authentication, you may also need to create an app-specific password.

### Forged senders

Anyone can write any `From` address, so a whitelisted domain alone does not prove who sent a message. Most mail providers check this on arrival and record the outcome in an `Authentication-Results` header:

```text
Authentication-Results: mx.example.com; dkim=pass header.d=example.org; dmarc=pass header.from=example.org
```

Set `TRUSTED_AUTH_SERVERS` to the name at the start of that header, here `mx.example.com`. A message is then moved only if a trusted server reports `dmarc=pass` for its `From` domain, or `dkim=pass` for that domain or its parent. If a trusted server reports `dmarc=fail`, the message is skipped.

- To find the name, view the source of a message you received, or run with `-dry-run` and look for `auth_servers` in the log. Only the names your own provider adds can be trusted, because a sender can add such headers too.
- If your provider adds several of these headers under different names, use the one that reports `dmarc`. For iCloud Mail, that is `dmarc.icloud.com`.
- List only names that appear exactly once on every message you receive. If a name appears more than once, only its topmost header is used, because the others may be forged.
- Your provider must remove forged headers that use its own name, as [RFC 8601](https://www.rfc-editor.org/rfc/rfc8601#section-5) requires.
- For skipped messages, `dmarc_failed_by` in the log names all servers that reported `dmarc=fail`, including earlier ones that were ignored.
- If this is not set, senders are not verified.

#### Forwarded messages

If an alias or forwarding service rewrites the `From` address, your provider can only verify that service, not the original sender. The service may add its own results for the original sender. `CHECK_FORWARDED_DMARC` decides whether they count:

- `false` (default): they are ignored. A message with a forged original sender is moved if the service forwards it.
- `true`: a message is skipped if any earlier server reported `dmarc=fail`. This also skips genuine messages whose sender has not set up DMARC correctly, for example when a bulk mail service signs them only with its own domain. A forged sender still goes unnoticed if the service adds no results, or if the imitated domain has no DMARC policy.

### Health checks

Any service that accepts HTTP GET requests works.

| Service | Up URL | Down URL |
|---|---|---|
| Uptime Kuma (Push monitor) | `https://<server>/api/push/<token>?status=up` | `https://<server>/api/push/<token>?status=down` |
| Healthchecks.io | `https://hc-ping.com/<id>` | `https://hc-ping.com/<id>/fail` |

- Configure the service to raise an alert after about three minutes without a signal. In Uptime Kuma, set the heartbeat interval to 180 seconds.
- Run the monitoring service on a different server than imap-automove.
- The down URL is requested when the login is rejected, a configured mailbox does not exist, or a message has failed to move for five minutes. Other connection problems show up as missing up signals.

## Trying it out

With `-dry-run`, the program logs the messages it would move without changing any mailbox.

```bash
cp .env.example .env
```

Fill in `.env`, save the password to the file named in `IMAP_PASSWORD_FILE`, and run:

```bash
(set -a; . ./.env; set +a; go run . -dry-run)
```

## Installing on a server

These steps require systemd 247 or later (check with `systemctl --version`).

1. Build for Linux on amd64 and copy the files to the server.

   ```bash
   CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -trimpath -ldflags="-s -w" -o dist/imap-automove .
   ```

   ```bash
   scp dist/imap-automove deploy/imap-automove.service .env.example <user>@<server>:
   ```

2. Install the files on the server.

   ```bash
   sudo install -d -m 700 /etc/imap-automove
   sudo install -m 755 imap-automove /usr/local/bin/imap-automove
   sudo install -m 644 imap-automove.service /etc/systemd/system/imap-automove.service
   sudo install -m 600 .env.example /etc/imap-automove/.env
   sudo install -m 600 /dev/null /etc/imap-automove/imap-password
   ```

3. In an editor, enter the password in `/etc/imap-automove/imap-password` and the settings in `/etc/imap-automove/.env`. Set the password file path to:

   ```text
   IMAP_PASSWORD_FILE=/run/credentials/imap-automove.service/imap-password
   ```

4. Start the service and follow its log.

   ```bash
   sudo systemctl daemon-reload
   sudo systemctl enable --now imap-automove
   journalctl -u imap-automove -f
   ```

## How it works

- Messages are moved with `MOVE` if the server supports it. Otherwise, the message is copied, and the original is deleted only after the server confirms the copy. This requires `UIDPLUS`. If the server supports neither, messages are copied and the originals are left in place.
- The age of a message is based on its topmost `Received` header, then the server's `INTERNALDATE`, then the `Date` header.
- Moved messages are recognized by a hash of their full headers.

## Known limitations

- A message that is already read when it is checked is skipped for good. Marking it as unread later does not cause it to be moved until the program restarts.
- The record of moved messages is lost on restart. Messages received within `LOOKBACK_MINUTES` may be moved again, even if you put them back in the source mailbox.
- If you move a message that was originally delivered elsewhere into the source mailbox, it is moved to the target mailbox once, unless it is older than `MAX_AGE_MINUTES`.
- If the connection drops while a message is being copied, the message may be duplicated. This is deliberate: a duplicate is better than a lost message.
- After an outage, messages that have become older than `MAX_AGE_MINUTES` are not moved.
- With `TRUSTED_AUTH_SERVERS`, a genuine message is skipped for good if a server could not verify it, for example because of a temporary DNS error, or because a mailing list changed it. With `CHECK_FORWARDED_DMARC=true`, this also applies to messages that an earlier server could not verify.

## Development

```bash
go vet ./... && go test -race ./...
```
