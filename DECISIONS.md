# Decisions

This file records where the build departs from `PLAN.md`, and why. Most departures come from two sources:
- The platform documentation, checked on 2026-12-17. The plan was written from memory, and its working agreement says the documentation wins.
- The goal that the bridge be as invisible as possible to the people on each side.

## Where current documentation differs from the plan

| Plan assumed | Documentation says | What the bridge does |
| --- | --- | --- |
| Discord upload limit is about 10 MB | 20 MiB per file since 2026-09 (50 or 100 MiB on boosted servers). About 25 MiB per request. Up to 10 attachments per message (long-standing figure; not restated in current docs). | The limit follows the server's boost tier. Files are batched under 10 files and 24 MiB per post. A larger file becomes a one-line note giving its name and size. |
| Webhook edit and delete inside a thread work like posting | `thread_id` is a query parameter on PATCH and DELETE `/webhooks/{id}/{token}/messages/{id}`, but discordgo does not send it | A custom `RequestOption` adds `thread_id` |
| `allowed_mentions` restricts pings | Webhooks parse user mentions by default | Every webhook post sends `parse: []` plus the explicit list of user IDs the bridge resolved, so `@everyone`, `@here` and roles never ping |
| Message updates are edits | Starting a thread fires a MESSAGE_UPDATE on the starter. Embeds resolving also send updates (discord-api-docs #5406). | An update without `edited_timestamp` is ignored. Every bridged message also stores a content hash, and an "edit" with an unchanged hash is dropped on both sides. Slack unfurls trigger `message_changed` the same way. |
| Editing or reacting in an archived thread works | Fails with code 50083. Posting through the webhook unarchives the thread. | Edits and reactions that hit 50083 unarchive the thread and retry once. New threads use the longest auto-archive time (7 days). |
| The starter message's author is added to a thread | Not documented | The bridge adds them explicitly (see below) |
| Slack files go through `files.upload` and are attributed to the bot, so text is posted first and the file follows as a bot post | `files.upload` is retired. The external flow is `files.getUploadURLExternal` then `files.completeUploadExternal`. The latter now accepts `username` and `icon_url`. | Files from Discord appear in Slack under the sender's own name and avatar, in the same thread. slack-go lacks those parameters, so that call is made directly. |
| `chat.delete` works on messages posted with `chat:write.customize` | The docs warn that messages "impersonating" a user cannot be deleted. It is unclear whether that covers customize posts. | If Slack refuses with `cant_delete_message`, the bridge edits the message to Slack's own wording, "_This message was deleted._". This is listed in `TESTING.md` as a live check. |
| `chat.update` behaves like a user edit | Bot messages never show "(edited)". Sending `text` without `blocks` drops blocks. | The bridge posts text only, so nothing is lost. The missing "(edited)" cannot be fixed and is listed under limitations. |
| Slack text is limited to roughly 40,000 characters | Text over 4,000 characters "may be split into multiple messages" by Slack itself | The splitter uses 4,000 for Slack, so every Slack part has a known `ts` |
| Bot scopes as listed | Listing channel members (`conversations.members`) and reading channel info need `channels:read` / `groups:read` | Both are added to `slack-manifest.yaml`. Stand-in roles and `bridge check` need them. |
| Deleting a Slack message is `message_deleted` | A thread root with replies turns into a `message_changed` whose inner subtype is `tombstone` | A tombstone is treated as a delete |
| Socket Mode acknowledgement | Ack each envelope; Slack retries up to 3 times. `retry_attempt` is in the envelope. | Each envelope is acked before any work. Redeliveries are dropped by `event_id`, using a window of the last 10,000 events, and by the message mapping. |
| Library versions | slack-go v0.36.0 (very active); discordgo v0.29.0 (maintained, slow); modernc.org/sqlite v1.64.0 | Those versions. Go 1.27.5 is pinned with mise. |

## Changes made so the bridge stays out of the way

- **A reply to a Slack thread whose root the bridge never saw.** The plan said to post it top-level with a quote of the root. Instead, the bridge posts the root once, under its author's name, then opens a Discord thread on it. That way every later reply in that Slack thread lands in one Discord thread rather than as a string of separate quoted posts. The same applies in reverse, to a Discord thread whose starter was never bridged.
- **Discord authors hear about Slack replies.** On Slack, the author of a message is notified of thread replies to it. When a Slack reply opens a Discord thread on a Discord person's message, the bridge adds that person to the thread, which gives them the same notification. This is controlled by `add_thread_members`.
- **Mentions of Slack-only people.** When a Slack message mentions a Slack-only person, Discord readers see their stand-in role as a highlighted `@alice (slack)` pill, the same thing Discord users type. It notifies nobody. This replaces plain `@alice` text.
- **Where the reply ping goes.** When a Discord inline reply quotes a Slack message, the Slack author's mention sits inside the quote line (`> @alice: lunch at noon?`). This reads like a quote and gives the notification a native Discord reply would.
- **Timestamps.** Each side's date token becomes the other side's (`<t:…>` ↔ `<!date^…>`), so readers on both platforms see the time in their own timezone.
- **Custom emoji.** If the other side has a custom emoji with the same name, the emoji crosses in both text and reactions.
- **Names Discord would reject.** Names containing "discord" or "clyde" get a look-alike letter (Cyrillic о/е) instead of a visible change, so the post still succeeds.
- **Link previews.** Previews are not bridged. Each platform makes its own from the URL, so readers see the preview native to their platform. If a Discord author suppresses a preview with `<url>`, the bridge suppresses the unfurl in Slack.
- **Attachments ride on the first part** of a split message, as they would in a native post, so later edits that change the part count never delete them.
- **Forwards, embeds, stickers and polls** from Discord arrive as short quoted text rather than as empty messages.
- **One Discord message, one Discord thread.** A Discord message with both text and a file becomes two Slack messages: the text, then the file posted under the sender's name. Slack people may reply under either one. Both replies land in the same Discord thread, and Discord replies go back under the text. For that reason the `threads` table allows several Slack threads to point at one Discord thread.
- **Retries never duplicate.** After a timeout or a 5xx, the post may already have gone through. Before retrying, the bridge looks for its own matching post from the last few seconds, and only resends if it finds none. discordgo's built-in resend after a 502 is turned off for this reason. Rate limits are retried straight away, since the platform did nothing.
- **Python prompts and links.** `>>>` inside a Discord code block is code, not a quote. Trailing punctuation and unbalanced brackets are kept out of bridged links, as both platforms' own link detection does. Long messages are never split inside a link or mention.
- **Name suffix.** There are two options, `slack_name_suffix` and `discord_name_suffix`, so a suffix can be shown on one side only. The plan's single `name_suffix` still works and fills whichever of the two is unset. Both are empty by default.
- **App names.** The Slack app is named "Discord bridge" in the manifest, and the README suggests "Slack bridge" for the Discord bot. Wherever the bridge has to show its own name, for example on a mirrored reaction ("Discord bridge reacted with 👍"), it then reads as "people over there did this".

## Options considered and rejected

- **Slack user groups as stand-ins for Discord people**, so Slack autocomplete could offer them. Rejected because:
  - bots and guests cannot be group members;
  - user groups need a paid plan and permission to manage them;
  - handles must be unique across the workspace;
  - the groups would show up across the whole workspace, not just the bridged channel.

  Slack people mention Discord people by typing their exact Discord name instead.
- **Image blocks with `slack_file`.** Rejected because uploading files with `username` and `icon_url` gives the same result with less risk.

## Additions to the schema in the plan

`messages` gains three columns:

| Column | Purpose |
| --- | --- |
| `slack_file_id` | Lets the bridge delete a file a Discord message posted to Slack |
| `has_text` | Marks parts that carry text, so edits rewrite only those and leave attachment-only parts alone |
| `src_hash` | Holds the content hash that tells real edits from platform no-op updates |

There is also a partial unique index per origin, so a redelivered message can never be stored twice.

## Open decisions: defaults built

All of these are config options. Changing one does not require code changes.

| Decision | Default | Option |
| --- | --- | --- |
| Discord inline replies | Top-level Slack post with a one-line quote | `discord_reply_mode = "thread"` |
| Slack "also send to channel" | Discord thread only | `slack_broadcast_mode = "thread_and_channel"` |
| Name suffix | None | `slack_name_suffix`, `discord_name_suffix` |
| Other bots | Bridged | `bridge_other_bots = false` |
| Stand-in roles | On | `standin_roles = false` |
| Catch-up | On, 24 h / 200 messages | `catchup`, `catchup_max_age`, `catchup_max_messages` |
| Module path | `bridge` | Change in `go.mod` |

## Known limitations

These are platform limits rather than missing features. The README repeats them.

- Bridged posts carry the APP/BOT badge on both sides. Clicking a bridged sender's name shows the bot or webhook, not a profile.
- Mirrored reactions come from the bridge, so on each side several people from the other side count as one reaction.
- Slack does not show "(edited)" on bot messages.
- Slack's autocomplete cannot list Discord people.
- Typing indicators, presence, pins and "remove all reactions" are not bridged.
- Catch-up replays missed messages only, both at startup and after a connection drop that lost events. Discord drops events when a session cannot be resumed, and Slack drops them when an outage outlasts its retries. Edits, deletes and reactions made during the gap are not replayed. Slack history only returns thread roots, so missed replies are caught up only in threads whose root falls inside the catch-up window.
- If Slack never reports where a file the bridge uploaded was shared, that file has no known message for a while. The bridge records it once its own `file_share` event arrives. Until then, a Slack reply under that file is posted top-level in Discord. The root is never re-bridged.
- If a Slack admin deletes a bridged copy of a Discord message, the Discord original stays. Moderating one side does not delete people's posts on the other.
