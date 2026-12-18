# Slack–Discord bridge: build plan

Dec 17, 2026 · @Chris Toshok

## Brief

Build a small self-hosted Go service that bridges one Slack channel and one Discord channel in both directions, with real thread mapping and per-sender names and avatars. It replaces a matterbridge deployment. This document is the full brief for the coding session that builds it; the reader is assumed to have no other context.

### Why matterbridge is being replaced

These are the failures the new bridge exists to fix, so treat each as a requirement:

- **Threads do not map.** Slack threads arrive in Discord as inline replies or flat messages, not as Discord threads, and Discord threads do not become Slack threads.
- **Mappings live in memory.** After a restart, edits, deletes and thread replies that refer to older messages stop resolving.
- **No identity or mention handling.** Threaded messages lose the sender’s name and avatar, and mentions do not translate between platforms.

### The community this serves

Almost nobody has an account on both platforms, and some Slack users will never join Discord. Everything must work with zero account linking. Linking two accounts is an optional extra for the few people who use both.

### What done looks like

- A message posted on either side appears on the other within a couple of seconds, under the sender’s display name and avatar.
- A reply in a Slack thread lands in a matching Discord thread, and a message in a Discord thread lands in the matching Slack thread, in both directions, including for threads started before the last restart.
- Edits, deletes, reactions and file attachments carry across.
- A Discord user can @-mention a Slack-only user and that user gets a real Slack notification.
- The bridge sees and touches exactly one channel on each side.
- Restarting the process loses nothing: no duplicate posts, no broken threads.
- It ships as a single static binary with a Dockerfile, a README covering setup on both platforms, and a test suite that passes.

## Scope and non-goals

Version 1 bridges one configured channel pair. The config format takes a list of pairs so a second pair can be added later, but only one needs to be tested.

**In scope**

- Text messages in both directions, with sender name and avatar
- Threads in both directions
- Edits and deletes
- Reactions
- File attachments
- Formatting translation between Slack mrkdwn and Discord markdown
- Mentions, including stand-in Discord roles for Slack-only users
- Optional account linking through a one-time code
- Persistent state in SQLite

**Out of scope**

- Direct messages and group DMs
- More than one Slack workspace or Discord server
- Posting as a real user through per-user OAuth tokens. All bridged posts come from the bot, styled with the sender’s name and avatar.
- Importing history from before the bridge was installed
- A web UI or admin dashboard
- Matrix, IRC or any third platform
- Typing indicators, presence, voice, pins, polls and stickers beyond a plain-text fallback
- Discord forum channels

## Architecture

One Go process holds two long-lived connections (Slack Socket Mode and the Discord gateway) and one SQLite file. No inbound ports are needed, so it runs behind NAT.

Each platform adapter turns raw platform events into a shared internal `Event` type. A router looks up the channel pair and hands the event to that pair’s worker. The worker processes events one at a time, consults the store, and calls the other adapter to post, edit or delete.

```
Slack Socket Mode --> slack adapter --+                  +--> discord adapter --> webhook / REST
                                      +--> router --> pair worker (serial) --> store (SQLite)
Discord gateway  --> discord adapter -+                  +--> slack adapter --> Web API
```

The serial worker per pair is deliberate. It guarantees a thread reply is never processed before the root message’s mapping has been written, which removes a whole class of races.

### Libraries

| Purpose | Library | Note |
| --- | --- | --- |
| Slack | `github.com/slack-go/slack` with its `socketmode` package | Socket Mode avoids a public HTTP endpoint |
| Discord | `github.com/bwmarrin/discordgo` | Gateway, REST and webhook execution |
| SQLite | `modernc.org/sqlite` | Pure Go, so the binary builds with `CGO_ENABLED=0` |
| Logging | `log/slog` from the standard library | JSON output |
| Config | TOML file plus environment variables for secrets | Any small TOML parser |

Keep dependencies to roughly this list. Check that each library is still maintained and supports the API calls named in this plan before committing to it.

### Package layout

```
cmd/bridge/            main, subcommands: run, check, selftest
internal/config/       config file and env loading, validation
internal/event/        the shared Event type and enums
internal/store/        SQLite access, embedded migrations
internal/router/       pair lookup, per-pair serial workers, retry queue
internal/slackside/    Socket Mode source, Web API sink
internal/discordside/  gateway source, webhook and REST sink
internal/format/       mrkdwn <-> Discord markdown, message splitting
internal/identity/     display names, avatars, mentions, stand-in roles, linking
```

The router depends on small interfaces for each side (`Post`, `Edit`, `Delete`, `React`, `EnsureThread`), not on the concrete clients. That lets the router and worker logic be tested with fakes and no network.

## Platform setup

The bridge is confined to one channel on each side by platform permissions first and by a hardcoded allowlist in code second. Both layers are required.

### Slack app

Ship a `slack-manifest.yaml` in the repo so the app can be created in one step. It needs:

- **Socket Mode** enabled, with an app-level token carrying `connections:write`
- **Bot scopes:** `channels:history`, `groups:history`, `chat:write`, `chat:write.customize`, `users:read`, `files:read`, `files:write`, `reactions:read`, `reactions:write`, `commands`
- **Event subscriptions:** `message.channels`, `message.groups`, `reaction_added`, `reaction_removed`, `member_joined_channel`, `member_left_channel`, `user_change`
- **Slash command:** `/bridge-link`

A Slack bot only receives message events for channels it has been invited to. Inviting it to the one bridged channel is the scoping mechanism on this side.

### Discord bot

- **Gateway intents:** Guilds, Guild Messages, Guild Message Reactions, plus the privileged Message Content and Guild Members intents, which must be switched on in the developer portal.
- **Channel permissions on the bridged channel only:** View Channel, Send Messages, Send Messages in Threads, Create Public Threads, Read Message History, Manage Webhooks, Add Reactions, Attach Files, Embed Links.
- **Everywhere else:** View Channel denied for the bot’s role.
- **Server-level:** Manage Roles, needed only for stand-in roles. The bot’s role must sit above the roles it creates.
- **Slash command:** `/link`, registered to the one guild.

On startup the bridge finds or creates one webhook in the bridged channel and reuses it for every outgoing post. Threads inherit permissions and the webhook from the parent channel.

Discord rejects webhook names and username overrides containing “discord” or “clyde”. Sanitise sender names before posting so a Slack user named “discord-fan” does not cause a failed post.

### The `check` subcommand

`bridge check` validates the whole setup and prints exactly what is missing: token validity, each required Slack scope, bot membership of the Slack channel, each Discord permission on the bridged channel, enabled intents, and webhook access. It exits non-zero on any failure. Build this early; it saves the most setup time.

## Data model

All state lives in one SQLite file in WAL mode, with migrations embedded in the binary and applied at startup. The persistent message and thread mappings are the core of the design: every edit, delete, reaction and thread reply resolves through them.

| Table | Columns | Purpose |
| --- | --- | --- |
| `messages` | `pair_id`, `slack_ts`, `discord_message_id`, `discord_channel_id`, `part_index`, `origin`, `origin_user_id`, `created_at` | One row per bridged message part. `discord_channel_id` is the thread ID when the message is inside a thread. |
| `threads` | `pair_id`, `slack_thread_ts`, `discord_thread_id` | One row per mapped thread |
| `reactions` | `pair_id`, `slack_ts`, `emoji`, `source_platform`, `source_user_id` | Who reacted with what, so the bot’s mirrored reaction is removed only when the last source reaction goes |
| `user_links` | `slack_user_id`, `discord_user_id`, `linked_at` | Accounts linked by their owner |
| `link_codes` | `code`, `slack_user_id`, `expires_at` | One-time linking codes |
| `standin_roles` | `slack_user_id`, `discord_role_id`, `role_name` | Discord roles that stand in for Slack-only users |
| `cursors` | `pair_id`, `last_slack_ts`, `last_discord_message_id` | Last event handled on each side, for catch-up after downtime |

Notes on `messages`:

- One source message can produce several destination messages, because of length splitting and file attachments. `part_index` orders them. Edits rewrite the parts; deletes remove all of them.
- Index both `(pair_id, slack_ts)` and `(pair_id, discord_message_id)`. Lookups run in both directions.
- `origin` records which side the message was first posted on. `origin_user_id` is that side’s user ID, used for mention-on-reply.
- Before bridging any incoming event, check whether its ID is already in this table. If it is, the event is the bridge’s own echo or a redelivery, and is skipped.

Rows are tiny and never need pruning at this scale.

## Message flows

Every flow follows the same pattern: translate the content, resolve the destination through the store, post, then write the new mapping before taking the next event.

### Slack to Discord

- **New top-level message.** Execute the webhook with `username`, `avatar_url` and `wait=true` so Discord returns the message ID. Store the mapping.
- **Thread reply** (the event’s `thread_ts` differs from its `ts`). Look up the thread. If there is no row, find the root’s Discord message, start a Discord thread from that message, and store the thread mapping. Name the thread from the first 80 or so characters of the root text. Then execute the webhook with `thread_id` set.
- **Reply to a root the bridge never saw.** Post at top level with a one-line quote of the root for context.
- **Edit** (`message_changed`). Edit the webhook message, passing `thread_id` when it is in a thread. If the part count changes, edit what exists and post or delete the remainder.
- **Delete** (`message_deleted`). Delete every mapped part through the webhook.
- **Reaction.** The bot adds the same emoji to the Discord message. Unicode emoji only; skip Slack custom emoji with no Discord equivalent.
- **File.** Download from `url_private` with the bot token in the Authorization header, then re-upload as a webhook attachment. Slack file URLs need authentication, so a bare link is useless to Discord users. If the file exceeds Discord’s upload limit, post the filename and size with a note that it was too large to bridge.

Handle these Slack message subtypes: none, `file_share`, `thread_broadcast`, `me_message`, `message_changed`, `message_deleted`. Ignore joins, leaves, topic changes and other system subtypes.

### Discord to Slack

- **New message in the bridged channel.** Call `chat.postMessage` with `username` and `icon_url`. Store the returned `ts`.
- **Message inside a thread under the bridged channel.** Look up the thread to get `thread_ts`. If there is no row, use the fact that a Discord thread started from a message shares that message’s ID: look up that ID in `messages`, use its `slack_ts` as `thread_ts`, and store the thread mapping.
- **Thread created without a starter message.** Post a Slack root message carrying the thread name under the creator’s identity, and map the thread to it.
- **Inline reply** (the message has a `message_reference` and is not in a thread). Post at top level, prefixed with a one-line quote of the message being replied to. See the open decisions for the alternative.
- **Edit and delete.** `chat.update` and `chat.delete` on each mapped part.
- **Reaction.** The bot calls `reactions.add`. A bot can add each emoji only once per message, so the `reactions` table tracks every source user and the bot’s reaction is removed when the last one goes.
- **File.** Download from the Discord CDN and re-upload to Slack. Discord CDN links are signed and expire, so linking is not durable. Slack attributes uploaded files to the bot, not to a custom username, so post the sender’s text message first and attach the file as a follow-up in the same place.

Render embeds, stickers and polls as a short plain-text fallback. Ignore Discord system messages such as joins, pins and boosts.

### Messages from other bots

Bridge messages from other bots and integrations by default; they are usually wanted. The bridge’s own output is always excluded, as described under reliability.

## Identity and mentions

Names and avatars need no mapping at all: the bridge copies them from the sending side on every post. Only mentions need a notion of who is who, and that is solved with stand-in roles plus optional linking.

### Display identity

- **Slack sender shown in Discord:** profile display name, falling back to real name, with the profile image. Cache `users.info` results and refresh on `user_change`.
- **Discord sender shown in Slack:** server nickname, falling back to global display name, then username, with the avatar URL.
- No platform suffix is added by default. Bridged posts already carry the APP badge on both sides. A configurable suffix such as “ (Discord)” is supported.

### Stand-in roles: Discord users mentioning Slack-only users

For each human member of the bridged Slack channel who has not linked an account, the bridge keeps a mentionable Discord role named like `alice (slack)`. Roles appear in Discord’s @ autocomplete, so Discord users tag Slack people the normal way.

- Sync roles at startup and on `member_joined_channel`, `member_left_channel` and `user_change`.
- When a bridged Discord message contains `<@&roleID>` for a stand-in role, rewrite it to `<@SLACKID>` so the Slack user gets a real notification.
- Delete the role when the user leaves the channel or links an account.
- Discord allows 250 roles per server. If the cap would be exceeded, log a warning and fall back to plain-text names.

### Slack users mentioning Discord users

Slack’s autocomplete only knows Slack users, so this direction relies on text matching:

- `<@SLACKID>` of a linked user becomes `<@discordID>`.
- `<@SLACKID>` of an unlinked user becomes plain `@displayname`. That person is not on Discord, so there is nobody to ping.
- Literal `@name` text that matches exactly one Discord member, by nickname, display name or username and ignoring case, becomes a real mention. Ambiguous or missing matches stay as text.

### Reply pings

When a Discord user replies inline to a message that originated in Slack, include `<@SLACKID>` of the original author in the bridged post, using `origin_user_id`. This gives Slack users the notification a native Discord reply would have produced.

### Broadcast mentions

Never let a broadcast cross the bridge. Slack’s `<!channel>`, `<!here>` and `<!everyone>` render as plain text in Discord. Discord’s `@everyone` and `@here` render as plain text in Slack. On every webhook post set `allowed_mentions` to only the specific user IDs the bridge resolved.

### Account linking

1. A user runs `/bridge-link` in Slack and gets an ephemeral reply with a one-time code that expires in 10 minutes.
2. They run `/link code:XXXX` in Discord. The reply is ephemeral.
3. The bridge stores the pair, deletes that user’s stand-in role, and from then on resolves their mentions to the real account in both directions.

`/bridge-link remove` unlinks. Nobody is asked to look up a user ID by hand.

## Formatting translation

The two platforms use different markup, and this is the most bug-prone part of the bridge, so it gets its own package and table-driven tests.

| Construct | Slack | Discord |
| --- | --- | --- |
| Bold | `*text*` | `**text**` |
| Italic | `_text_` | `*text*` or `_text_` |
| Strikethrough | `~text~` | `~~text~~` |
| Link with label | \`\<https://x.y | label>\` |
| Bare link | `<https://x.y>` | `https://x.y` |
| User mention | `<@U123>` | `<@123>` |
| Channel mention | \`<#C123 | name>\` |
| Standard emoji | `:thumbsup:` shortcode | Unicode character |
| Custom emoji | `:name:` | `<:name:123>` |
| Escapes | `&amp;` `&lt;` `&gt;` | none |
| Timestamp | none | `<t:1700000000:f>` |

Rules:

- **Prefer Slack’s structured form.** When a Slack message carries `rich_text` blocks, build the Discord text from those instead of regex-parsing the `text` field. Fall back to `text` only when blocks are absent.
- **Never transform inside code.** Inline code and fenced code blocks pass through unchanged in both directions.
- **Emoji.** Slack sends standard emoji as shortcodes; convert them to Unicode for Discord using an embedded shortcode table. Custom emoji cross as `:name:` text.
- **Channel mentions** to channels outside the bridge render as `#name` text.
- **Discord-only constructs.** Timestamps render as a formatted date, headings become bold lines, spoilers pass through as written.
- **Escaping.** Escape `&`, `<` and `>` in everything sent to Slack, so that user text can never produce a Slack control sequence.

### Length limits

Discord caps a message at 2,000 characters. Split longer Slack messages at paragraph, then line, then word boundaries, never inside a code block without closing and reopening the fence. Each part gets its own `part_index` row. Slack’s limit is far higher but still finite; apply the same splitter with Slack’s limit.

## Reliability

The bridge must never loop, never duplicate, and never lose a thread across a restart. These are the mechanisms.

- **Loop prevention.** On Discord, drop any message whose `webhook_id` is the bridge’s webhook or whose author is the bridge’s bot. On Slack, drop any event whose `bot_id` or `app_id` is the bridge’s own. As a second layer, drop any event whose message ID is already in `messages`.
- **Ordering.** One worker goroutine per channel pair takes events from a queue and handles them strictly one at a time, including the store write. A reply cannot overtake its root.
- **Duplicate delivery.** Slack can redeliver events. Acknowledge each Socket Mode envelope immediately, before doing any work, and deduplicate on the event’s ID and on the `messages` lookup.
- **Rate limits.** Honour `Retry-After` on both platforms. Webhook execution and `chat.postMessage` both have per-channel limits, so the worker retries with backoff instead of failing. After a bounded number of attempts, log the event as dropped at error level with enough detail to replay it by hand.
- **Reconnects.** Both libraries reconnect on their own. Log every connection state change.
- **Catch-up after downtime.** On startup, read `cursors` and fetch what was missed on each side: Slack `conversations.history` and `conversations.replies` since the last `ts`, Discord messages after the last ID. Replay through the normal worker. Cap the replay at 24 hours or 200 messages per side, whichever is smaller, and log if the cap cut it short.
- **Graceful shutdown.** On SIGTERM stop accepting events, drain the queue, then close the database.
- **Observability.** One structured log line per bridged event: pair, direction, source ID, destination ID, latency. Message bodies are logged only at debug level. Expose `/healthz` on an optional local port, reporting both connection states.
- **Secrets.** Tokens come from the environment only and are never logged, including in error messages from the HTTP clients.

## Config and deployment

The bridge runs as one static binary with a config file, three secrets in the environment, and one data directory.

```toml
# bridge.toml
db_path = "/data/bridge.db"
health_addr = "127.0.0.1:8080"   # optional

[[pair]]
name = "main"
slack_channel = "C0123456789"
discord_guild = "123456789012345678"
discord_channel = "234567890123456789"

[options]
name_suffix = ""                 # e.g. " (Discord)"
standin_roles = true
bridge_other_bots = true
discord_reply_mode = "quote"     # or "thread"
catchup_max_age = "24h"
catchup_max_messages = 200
```

Secrets: `SLACK_BOT_TOKEN`, `SLACK_APP_TOKEN`, `DISCORD_BOT_TOKEN`.

Deliverables for deployment:

- `Dockerfile` producing a small image from a `CGO_ENABLED=0` build, on a distroless or scratch base, running as a non-root user
- `docker-compose.yml` with a named volume for `/data` and an `.env.example`
- A sample systemd unit for running the bare binary
- `README.md` covering: creating the Slack app from the manifest, creating the Discord bot and setting channel permissions, finding the channel IDs, running `bridge check`, and starting the service

Subcommands: `bridge run`, `bridge check`, `bridge selftest`.

## Milestones and verification

Build in this order, with a commit at the end of each milestone. Each one leaves a working bridge that does more than the last.

1. **Scaffold.** Module, config loading, store with migrations, both connections established, `bridge check` working. Done when `check` passes against real credentials and reports each missing permission by name when one is removed.
2. **Plain messages.** Top-level text both ways with sender name and avatar, loop prevention, persistent mapping. Done when a message from each side appears once on the other and nothing echoes.
3. **Threads.** Both directions, including threads whose root was bridged before a restart. Done when a reply in an old thread lands in the right thread after the process has been restarted.
4. **Edits, deletes and formatting.** The full translation table and message splitting. Done when the formatting test table passes and a live edit and delete carry across in both directions, inside and outside threads.
5. **Files and reactions.** Done when an image posted on each side is viewable on the other by someone with no account there, and adding then removing a reaction is mirrored.
6. **Mentions and linking.** Stand-in roles, mention rewriting, reply pings, broadcast suppression, `/bridge-link` and `/link`. Done when a Discord user mentioning a stand-in role produces a Slack notification, and linking removes the role.
7. **Hardening.** Rate-limit retries, catch-up after downtime, graceful shutdown, health endpoint, Dockerfile, README. Done when stopping the bridge, posting on both sides, and restarting delivers the missed messages exactly once.

### Tests

- **Formatting:** table-driven cases in both directions, covering every row of the translation table, nested markup, code blocks, and splitting at each boundary type.
- **Store:** mapping round trips, multi-part messages, reaction counting.
- **Router and worker:** driven with fake adapters behind the interfaces. Cover the thread-creation paths, the echo check, duplicate delivery, and an edit that changes the part count.
- `go vet` and `go test -race ./...` pass.

### Live verification

Unit tests cannot prove the platform calls are right. `bridge selftest` posts a marked message on each side, waits for it to arrive on the other, replies in a thread, edits, deletes, and cleans up, reporting pass or fail per step.

Running it needs credentials for a test Slack workspace and a test Discord server. If those are not present in the environment, build and unit-test everything, say plainly that live behaviour is unverified, and list the manual checks in `TESTING.md`. Do not report a milestone as verified on the strength of unit tests alone.

### Working agreement

- Where this plan and the current platform documentation disagree, the documentation wins. Note the difference in `DECISIONS.md`.
- The open decisions in the last section have defaults. Use the defaults and keep going; do not stop to ask.
- Stop and ask only if a requirement in the brief turns out to be impossible on one of the platforms.

## Things to verify and open decisions

### Verify against current documentation before relying on them

The API details in this plan were written from memory and were not checked against live documentation. Both platforms change. Confirm each of these early, ideally during milestone 1:

- Discord webhook execution: the `thread_id` and `wait` parameters, per-message `username` and `avatar_url`, the banned substrings in names, and the rate limit per webhook
- Editing and deleting webhook messages inside a thread
- That a thread started from a message has the same ID as that message
- Discord’s current upload size limit for bots and webhooks
- Which Discord intents are privileged and required for message content and member lookup
- Slack’s current file upload flow. The older `files.upload` method was retired in favour of an upload-URL flow; confirm the current method names and whether an upload can target a thread.
- That `chat.update` and `chat.delete` work on messages posted with `chat:write.customize` overrides
- The current list of Slack message subtypes, and Socket Mode acknowledgement and redelivery behaviour
- Slack’s text length limit for `chat.postMessage`
- Current versions and maintenance status of `slack-go/slack`, `discordgo` and `modernc.org/sqlite`

### Open decisions, with the default to build

| Decision | Default | Alternative |
| --- | --- | --- |
| Discord inline replies | Top-level Slack post with a one-line quote | Post as a Slack thread reply under the referenced message |
| Slack “also send to channel” replies | Post in the Discord thread only | Also post a copy in the channel |
| Name suffix on bridged posts | None | “ (Discord)” and “ (Slack)” |
| Messages from other bots | Bridged | Dropped |
| Stand-in roles | On | Off, with plain-text names |
| Catch-up after downtime | On, capped at 24 hours or 200 messages | Off |
| Repo and module path | Placeholder `bridge` | Set by the owner |

Each default is a config option where the table shows an alternative, so changing course later is a config edit, not a rewrite.
