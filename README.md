# Slack–Discord bridge

A small self-hosted service that joins one Slack channel and one Discord channel so they behave like a single conversation. People on each side see the other side's messages under the sender's own name and avatar. Threads, edits, deletes, reactions, files and mentions all carry across. Nobody needs an account on both platforms.

It is one static Go binary with one SQLite file. It makes only outbound connections (Slack Socket Mode and the Discord gateway), so it runs behind NAT with no public endpoint.

## What people on each side see

| A Slack person does… | Discord people see… |
| --- | --- |
| Posts a message | The message under their Slack name and avatar |
| Replies in a thread | The reply in a Discord thread on that message. The thread is created if needed and named after the first message. |
| Edits or deletes | The same edit or delete |
| Reacts | The same reaction |
| Uploads a file | The file attached to the message, viewable without a Slack account |
| Mentions a Discord person by typing `@theirname` | A real mention that notifies them |

| A Discord person does… | Slack people see… |
| --- | --- |
| Posts a message | The message under their server nickname and avatar |
| Posts in a thread | The reply in the matching Slack thread |
| Replies inline | A one-line quote of the message being replied to, then their text. If the quoted message came from Slack, its author is mentioned and notified. |
| Edits or deletes | The same edit or delete |
| Reacts | The same reaction |
| Uploads a file | The file, posted under their name |
| Mentions `@alice (slack)` | A real Slack mention of Alice, who gets a notification |

The `alice (slack)` mention works through **stand-in roles**. For every person in the Slack channel, the bridge keeps a mentionable Discord role named after them. That role is what Discord autocomplete offers when you type `@alice`. These roles have no members and no permissions, and they are removed when the person leaves the channel.

## Setup

You need admin rights in the Slack workspace and the Discord server. Plan on about 20 minutes. Run `bridge check` at the end; it names anything still missing.

### 1. Create the Slack app

1. Go to <https://api.slack.com/apps> and choose **Create New App → From an app manifest**. Pick the workspace and paste `slack-manifest.yaml`. This sets the scopes, events, Socket Mode and the `/bridge-link` command.
2. **Basic Information → App-Level Tokens → Generate Token and Scopes**. Add the `connections:write` scope. This is `SLACK_APP_TOKEN` (`xapp-…`).
3. **Install App → Install to Workspace**. The **Bot User OAuth Token** is `SLACK_BOT_TOKEN` (`xoxb-…`).
4. In the Slack channel you want to bridge, run `/invite @Discord bridge`. A Slack bot only receives events from channels it has joined, so this is what confines the bridge to that one channel.
5. Find the channel ID: open the channel name, then look under **About** at the bottom (`C0123456789`).

### 2. Create the Discord bot

1. Go to <https://discord.com/developers/applications>, choose **New Application**, and name it, for example "Slack bridge".
2. Under **Bot**:
   - Choose **Reset Token**. The token is `DISCORD_BOT_TOKEN`.
   - Under **Privileged Gateway Intents**, turn on **Server Members Intent** and **Message Content Intent**.
3. Under **OAuth2 → URL Generator**, tick the scopes `bot` and `applications.commands`, and the bot permission **Manage Roles**. Open the generated URL and add the bot to your server.
4. Confine the bot to one channel. The bridge also checks this in code, but the platform permissions come first.
   - In the bridged channel, open **Edit Channel → Permissions → Add members or roles**, pick the bot's role, and allow: View Channel, Send Messages, Send Messages in Threads, Create Public Threads, Read Message History, Manage Webhooks, Add Reactions, Attach Files, Embed Links.
   - Everywhere else, deny **View Channel** for the bot's role. Setting this on each category is the quickest way. `bridge check` lists any channel the bot can still see.
5. In **Server Settings → Roles**, keep the bot's role above the stand-in roles it creates. New roles appear at the bottom, so this is normally already true.
6. Turn on **Developer Mode** (User Settings → Advanced). Then right-click the server and **Copy Server ID**, and right-click the channel and **Copy Channel ID**.

### 3. Configure

```sh
cp bridge.example.toml bridge.toml   # set the three IDs
cp .env.example .env                 # set the three tokens
```

Secrets are read only from the environment and never logged. `bridge.example.toml` documents every option. Its defaults keep the bridge as unobtrusive as possible:

- No name suffix is added.
- Stand-in roles are on.
- Discord inline replies become Slack quotes.
- Slack "also send to channel" replies go to the Discord thread only.
- Missed messages are replayed after downtime.

### 4. Check

```sh
set -a; . ./.env; set +a
bridge check -config bridge.toml
```

`check` verifies the following and prints exactly what is missing:

- Both Slack tokens, every bot scope, and the bot's membership of the channel
- The Discord token and the two privileged intents
- Every channel permission, and webhook access
- That the bot sees no other Discord channel
- Manage Roles, and the bot's role position

It exits non-zero on any failure.

### 5. Run

With Docker Compose:

```sh
docker compose up -d --build
docker compose logs -f
```

Or the bare binary (requires Go; `mise install` gets the pinned version):

```sh
mise run build                      # CGO_ENABLED=0 static binary in bin/bridge
set -a; . ./.env; set +a
bin/bridge run -config bridge.toml
```

`deploy/bridge.service` is a hardened systemd unit for the binary.

On the first run the bridge creates its webhook in the Discord channel and registers `/link`. It also creates the stand-in roles. It does not import any history: only messages posted from then on are bridged.

## Linking accounts (optional)

Nobody has to link anything. Linking helps the few people who use both platforms, so a mention of them on either side reaches them where they are.

1. In Slack, run `/bridge-link`. Only you see the reply, which contains a code.
2. In Discord, run `/link code:XXXXXX` within 10 minutes.

From then on, `@you` in Slack becomes a real mention of your Discord account, and the reverse. Your stand-in role is removed, since Discord people can now mention you directly. To undo it, run `/bridge-link remove` in Slack.

## Operating it

- **Logs** are JSON on stdout, with one line per bridged event: pair, direction, source ID, destination IDs and latency. Message bodies appear only with `log_level = "debug"`. A dropped event is logged at error level with enough detail to replay it by hand.
- **Health:** with `health_addr` set, `GET /healthz` returns `{"slack":true,"discord":true}`. It returns 503 if either connection is down. Both libraries reconnect on their own.
- **Restarts lose nothing.** Every message and thread mapping is in SQLite. On startup the bridge replays what it missed on both sides through the normal path, capped at `catchup_max_age` / `catchup_max_messages`, and skips anything it already bridged. SIGTERM stops intake, drains the queue, then closes the database.
- **Backups:** the whole state is the one `bridge.db` file. Copy it with `sqlite3 bridge.db ".backup bridge-backup.db"` while the bridge is running.
- **`bridge selftest`** exercises a running bridge end to end on both platforms. See `TESTING.md`.

## Limits that cannot be hidden

Some differences come from what the platforms allow bots to do. `DECISIONS.md` has the full list and reasoning.

- Bridged posts carry the platform's APP/BOT badge.
- On each side, a mirrored reaction comes from the bridge, so several people reacting with 👍 on the other side count as one.
- Slack does not show "(edited)" on bot posts, so an edit made on Discord is silent in Slack.
- Slack's @-autocomplete cannot offer Discord people. Typing `@name` with their exact Discord name still makes a real mention.
- Edits, deletes and reactions made while the bridge was down are not replayed; missed messages are.

## Development

```sh
mise install          # pinned Go toolchain
mise run test         # go vet + go test -race ./...
```

| Package | Role |
| --- | --- |
| `cmd/bridge` | `run`, `check`, `selftest` |
| `internal/config` | TOML and environment loading, validation |
| `internal/event` | The platform-neutral event |
| `internal/store` | SQLite state, embedded migrations |
| `internal/router` | Routes events to per-pair serial workers. This is where bridging logic lives, tested with fake platforms. |
| `internal/slackside` | Socket Mode source, Web API sink |
| `internal/discordside` | Gateway source, webhook and REST sink |
| `internal/format` | mrkdwn and rich_text ↔ Discord markdown, emoji, splitting |
| `internal/identity` | Names, avatars, mentions, stand-in roles, linking |

The emoji table is generated from iamcal/emoji-data, the source of Slack's shortcodes. Regenerate it with `go run ./tools/genemoji emoji.json > internal/format/emoji.tsv`.
