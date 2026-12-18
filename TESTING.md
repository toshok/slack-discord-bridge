# Testing

## Status

| Layer | State |
| --- | --- |
| Unit tests (`mise run test`: `go vet` and `go test -race ./...`) | Pass |
| Docker image build (`docker build .`) | Builds and runs (`bridge version`); image is about 15 MB, non-root |
| `bridge check` against real workspaces | **Not yet run** |
| `bridge selftest` against real workspaces | **Not yet run** |
| Milestones 1–7 "done when" checks | **Unverified live.** Every one depends on real Slack and Discord behaviour. |

No credentials for a test Slack workspace or Discord server were available while this was built. Live behaviour is therefore unverified. Do not treat a milestone as verified until the live checks below have passed.

## What the unit tests cover

- **Formatting** (`internal/format`). Table-driven tests in both directions, covering:
  - every row of the plan's translation table;
  - nested and adjacent markup, and literal `*` and `_` that must not become markup;
  - code spans and fences, which pass through untouched;
  - Slack rich_text blocks: styles, lists, quotes, preformatted text, users, channels, broadcasts, emoji with skin tones, dates;
  - emoji lookup in both directions;
  - splitting at paragraph, line and word boundaries, hard cuts that keep runes whole, UTF-16 counting, and code fences closed and reopened across parts.
- **Store** (`internal/store`):
  - mapping round trips in both directions, multi-part messages and file parts;
  - replacing parts after an edit;
  - reaction counting per platform;
  - link codes, including expiry and single use;
  - cursors that never move backwards;
  - migrations that survive reopening the file.
- **Router and worker** (`internal/router`), driven with fake platforms:
  - echo suppression and duplicate delivery;
  - thread creation in both directions, including after a restart;
  - a thread whose root the bridge never saw, a Discord thread without a starter, and a Discord thread on an unbridged starter;
  - inline replies in quote and thread modes, including the reply ping;
  - an edit that grows to three parts and shrinks back to one;
  - edits and deletes inside threads, and the delete fallback;
  - reaction counting across users, including skin tones and custom emoji;
  - retries with Retry-After, and dropping an event after the retry limit;
  - files on the first part and the too-large note;
  - broadcast modes;
  - routing that drops other channels, and serial ordering of a burst of replies;
  - catch-up replay that delivers exactly once.
- **Retries and recovery** (`internal/router`, both adapters):
  - a failure after the platform accepted the post never produces a second copy;
  - discordgo does not resend a post after a 502;
  - the bridge never treats one of its own posts as a thread root to bridge;
  - Slack replies under a Discord message's text and under its file share one Discord thread;
  - edits that add a caption or remove all text are handled.
- **Slack adapter** (`internal/slackside`):
  - event translation for every handled subtype, including unfurl updates, tombstones, own-bot filtering and shared-message attachments;
  - the upload flow sending `username`/`icon_url`;
  - error classification, including rate limits with Retry-After;
  - catch-up ordering and capping.

  These run against a fake Web API server.
- **Discord adapter** (`internal/discordside`):
  - message translation: nicknames, guild avatars, own webhook and bot filtering, system messages, replies, forwards, embeds, stickers and polls;
  - name sanitising;
  - the permission algorithm;
  - snowflake time;
  - webhook post, edit and delete with `thread_id`;
  - `allowed_mentions`;
  - unarchive-and-retry on code 50083, and "thread already exists" handling;
  - that errors never contain the webhook token.

  The REST tests run against a fake HTTP transport.
- **Commands** (`cmd/bridge`): the startup gate, and `/bridge-link` and `/link` replies including link and unlink.

## Live verification

### Prerequisites

- A test Slack workspace and a test Discord server, set up as in README steps 1–4.
- `bridge check` passing.
- For `selftest`, `SELFTEST_SLACK_TOKEN`: a Slack token that is not the bridge's own, so the bridge treats its posts as a person's. A user token (`xoxp-…`) from a second app with `chat:write`, `reactions:write` and `channels:history` works.
- `bridge_other_bots = true`, because selftest posts on Discord through a temporary webhook.

### Automated: `bridge selftest`

Start the bridge, then in another shell:

```sh
set -a; . ./.env; set +a
bridge selftest -config bridge.toml
```

It reports pass or fail for each step:
1. A message each way.
2. A thread reply each way.
3. An edit each way.
4. A reaction added and removed.
5. A delete each way.

Then it cleans up its messages and its temporary webhook.

### Manual checks

Tick these off by hand. The items marked ⚠ are behaviours the platform documentation does not settle; they need a human to look.

**Milestone 1: scaffold**
- [ ] `bridge check` passes.
- [ ] Remove one Discord channel permission, such as Add Reactions, and confirm that `check` names it. Remove the `reactions:write` scope and reinstall, and confirm that `check` names it.
- [ ] Give the bot View Channel on a second channel; `check` lists it.

**Milestone 2: plain messages**
- [ ] A Slack message appears once in Discord, under the sender's display name and avatar.
- [ ] A Discord message appears once in Slack, under the sender's server nickname and avatar.
- [ ] Nothing echoes back. Watch for 30 seconds after each post.
- [ ] A Slack user named "discord-fan" posts successfully, and their name reads normally.

**Milestone 3: threads**
- [ ] A Slack thread reply lands in a Discord thread on the right message. The thread is named after the root.
- [ ] A Discord thread message lands in the matching Slack thread.
- [ ] Restart the bridge. A reply in a thread started before the restart lands in the same thread on both sides.
- [ ] ⚠ When a Slack reply opens a thread on a Discord person's message, that person sees the thread and is notified.
- [ ] A Slack reply to a root from before the bridge existed: the root appears once in Discord under its author, and the reply is threaded under it.
- [ ] Reply in a Discord thread archived more than 7 days ago: it unarchives and the message bridges. Edit a bridged message inside it: the edit applies.

**Milestone 4: edits, deletes, formatting**
- [ ] Bold, italic, strikethrough, links, code, quotes, lists and emoji look right on both sides.
- [ ] Edit and delete carry across in both directions, both inside and outside threads.
- [ ] A Slack message longer than 2,000 characters arrives as several Discord messages. Editing it shorter removes the extra parts.
- [ ] Posting a URL in Slack does not produce a Discord edit when Slack's preview arrives, and the reverse.
- [ ] ⚠ `chat.update` on a bridged Discord→Slack message keeps the sender's name and icon.
- [ ] ⚠ `chat.delete` on a bridged Discord→Slack message removes it. If Slack refuses, the message should instead read "_This message was deleted._" and the log shows `cant_delete_message`. Record which happened.

**Milestone 5: files and reactions**
- [ ] An image posted in Slack is viewable in Discord by someone with no Slack account.
- [ ] An image posted in Discord is viewable in Slack.
- [ ] ⚠ The image appears under the Discord sender's name, not the app's. (`files.completeUploadExternal` `username` and `icon_url`.)
- [ ] A non-image file such as a PDF crosses both ways.
- [ ] A file over 20 MB from Slack produces the "too large to bridge" note in Discord.
- [ ] Add then remove a reaction on each side, and confirm it is mirrored. Two Discord people react 👍: Slack shows one bridged 👍, which goes only when both have removed theirs.

**Milestone 6: mentions and linking**
- [ ] Stand-in roles exist for each human in the Slack channel, are mentionable, and are offered by Discord autocomplete. ⚠ (Autocomplete of zero-member roles is client behaviour, not documented.)
- [ ] A Discord person mentions `@alice (slack)`, and Alice gets a real Slack notification.
- [ ] A Slack person mentions a Slack-only person: Discord shows the role pill, and no Discord notification is sent.
- [ ] A Slack person types `@exactdiscordname`, and that Discord person is notified.
- [ ] `<!here>` in Slack and `@everyone` in Discord notify nobody on the other side.
- [ ] A Discord inline reply to a Slack person's message notifies them in Slack.
- [ ] `/bridge-link` → `/link code:…`: the stand-in role disappears, and mentions in both directions become real mentions. `/bridge-link remove` brings the role back.
- [ ] A person leaves the Slack channel, and their role is deleted within a few seconds.

**Milestone 7: hardening**
- [ ] Post a Discord message with text and an image. In Slack, reply under the image, then under the text: both replies land in one Discord thread. Reply in that thread on Discord: the reply goes under the text in Slack.
- [ ] Disconnect the network for 5 minutes while both sides post, then reconnect. The log shows `reconnect catch-up`, and every missed message arrives once.
- [ ] Stop the bridge, post on both sides including a thread reply, then start it again. The missed messages arrive exactly once, in order.
- [ ] Post a burst of 20 messages quickly. All arrive in order. Rate-limit retries appear as `retrying` log lines, not as drops.
- [ ] SIGTERM while busy: the queue drains and the process exits cleanly.
- [ ] `/healthz` returns 200 normally. It returns 503 within a minute of cutting network access, and recovers on its own.
- [ ] No token appears anywhere in the logs, including at `log_level = "debug"`.
