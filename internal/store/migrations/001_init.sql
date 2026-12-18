-- One row per bridged message part. For a message first posted on Slack,
-- every row shares slack_ts and each row holds one Discord part; for a
-- message first posted on Discord, every row shares discord_message_id and
-- each row holds one Slack part. discord_channel_id is the thread ID when the
-- Discord side of the message lives in a thread.
CREATE TABLE messages (
    pair_id            TEXT    NOT NULL,
    slack_ts           TEXT,
    slack_file_id      TEXT,
    discord_message_id TEXT    NOT NULL,
    discord_channel_id TEXT    NOT NULL,
    part_index         INTEGER NOT NULL,
    -- 0 for a part that carries only attachments; edits skip those parts.
    has_text           INTEGER NOT NULL DEFAULT 1,
    origin             TEXT    NOT NULL CHECK (origin IN ('slack', 'discord')),
    origin_user_id     TEXT    NOT NULL,
    src_hash           TEXT    NOT NULL DEFAULT '',
    created_at         INTEGER NOT NULL
);
CREATE INDEX messages_slack ON messages (pair_id, slack_ts);
CREATE INDEX messages_discord ON messages (pair_id, discord_message_id);
CREATE INDEX messages_slack_file ON messages (slack_file_id) WHERE slack_file_id IS NOT NULL;
CREATE UNIQUE INDEX messages_slack_part ON messages (pair_id, slack_ts, part_index) WHERE origin = 'slack';
CREATE UNIQUE INDEX messages_discord_part ON messages (pair_id, discord_message_id, part_index) WHERE origin = 'discord';

CREATE TABLE threads (
    pair_id           TEXT NOT NULL,
    slack_thread_ts   TEXT NOT NULL,
    discord_thread_id TEXT NOT NULL,
    PRIMARY KEY (pair_id, slack_thread_ts)
);
-- Not unique: one Discord message can have several Slack parts (text, then
-- files), and Slack people may thread under any of them. All of those Slack
-- threads feed the one Discord thread; Discord replies go to the earliest.
CREATE INDEX threads_discord ON threads (pair_id, discord_thread_id);

-- Who reacted with what. slack_ts is the Slack ts of the message's first
-- part, which identifies the bridged message from either side.
CREATE TABLE reactions (
    pair_id         TEXT NOT NULL,
    slack_ts        TEXT NOT NULL,
    emoji           TEXT NOT NULL,
    source_platform TEXT NOT NULL,
    source_user_id  TEXT NOT NULL,
    PRIMARY KEY (pair_id, slack_ts, emoji, source_platform, source_user_id)
);

CREATE TABLE user_links (
    slack_user_id   TEXT PRIMARY KEY,
    discord_user_id TEXT NOT NULL UNIQUE,
    linked_at       INTEGER NOT NULL
);

CREATE TABLE link_codes (
    code          TEXT PRIMARY KEY,
    slack_user_id TEXT NOT NULL,
    expires_at    INTEGER NOT NULL
);

CREATE TABLE standin_roles (
    slack_user_id   TEXT PRIMARY KEY,
    discord_role_id TEXT NOT NULL UNIQUE,
    role_name       TEXT NOT NULL
);

CREATE TABLE cursors (
    pair_id                 TEXT PRIMARY KEY,
    last_slack_ts           TEXT NOT NULL DEFAULT '',
    last_discord_message_id TEXT NOT NULL DEFAULT ''
);
