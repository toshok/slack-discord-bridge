// Package store keeps all bridge state in one SQLite file: message and thread
// mappings, reactions, account links, stand-in roles and catch-up cursors.
package store

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"embed"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"math/big"
	"sort"
	"strconv"
	"strings"
	"time"

	_ "modernc.org/sqlite"
)

//go:embed migrations/*.sql
var migrations embed.FS

// Store wraps the database.
type Store struct {
	db  *sql.DB
	now func() time.Time
}

// Open opens (creating if needed) the database at path, switches it to WAL
// mode and applies any pending migrations. Use ":memory:" in tests.
func Open(ctx context.Context, path string) (*Store, error) {
	dsn := path
	if path == ":memory:" {
		// A shared in-memory DB so every pooled connection sees the same data.
		dsn = fmt.Sprintf("file:mem%d?mode=memory&cache=shared", time.Now().UnixNano())
	}
	sep := "?"
	if strings.Contains(dsn, "?") {
		sep = "&"
	}
	dsn += sep + "_pragma=busy_timeout(5000)&_pragma=foreign_keys(1)&_pragma=journal_mode(WAL)&_pragma=synchronous(NORMAL)"
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1) // SQLite has one writer; one connection keeps writes serial and simple.
	s := &Store{db: db, now: time.Now}
	if err := s.migrate(ctx); err != nil {
		db.Close()
		return nil, err
	}
	return s, nil
}

// Close closes the database.
func (s *Store) Close() error { return s.db.Close() }

func (s *Store) migrate(ctx context.Context) error {
	if _, err := s.db.ExecContext(ctx, `CREATE TABLE IF NOT EXISTS schema_migrations (version INTEGER PRIMARY KEY)`); err != nil {
		return err
	}
	names, err := fs.Glob(migrations, "migrations/*.sql")
	if err != nil {
		return err
	}
	sort.Strings(names)
	for _, name := range names {
		base := strings.TrimPrefix(name, "migrations/")
		v, err := strconv.Atoi(strings.SplitN(base, "_", 2)[0])
		if err != nil {
			return fmt.Errorf("migration %s: bad version prefix", name)
		}
		var n int
		if err := s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM schema_migrations WHERE version = ?`, v).Scan(&n); err != nil {
			return err
		}
		if n > 0 {
			continue
		}
		body, err := migrations.ReadFile(name)
		if err != nil {
			return err
		}
		tx, err := s.db.BeginTx(ctx, nil)
		if err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, string(body)); err != nil {
			tx.Rollback()
			return fmt.Errorf("migration %s: %w", name, err)
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO schema_migrations (version) VALUES (?)`, v); err != nil {
			tx.Rollback()
			return err
		}
		if err := tx.Commit(); err != nil {
			return err
		}
	}
	return nil
}

// Origin is the platform a bridged message was first posted on.
type Origin string

const (
	OriginSlack   Origin = "slack"
	OriginDiscord Origin = "discord"
)

// Part is one row of the messages table: one destination part of a bridged
// message.
type Part struct {
	PairID           string
	SlackTS          string // empty for a Slack file part with no known message
	SlackFileID      string // set when the Slack side of this part is an uploaded file
	DiscordMessageID string
	DiscordChannelID string // the channel, or the thread when the Discord side is in a thread
	PartIndex        int
	FilesOnly        bool // the part carries only attachments, no text
	Origin           Origin
	OriginUserID     string
	SrcHash          string
	CreatedAt        time.Time
}

// Hash returns the content hash stored with a message, used to tell real
// edits from platforms' no-op update events (unfurls, embeds, thread starts).
func Hash(parts ...string) string {
	h := sha256.New()
	for _, p := range parts {
		h.Write([]byte(p))
		h.Write([]byte{0})
	}
	return hex.EncodeToString(h.Sum(nil)[:12])
}

// SaveParts records every part of one bridged message in one transaction.
func (s *Store) SaveParts(ctx context.Context, parts []Part) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	for _, p := range parts {
		created := p.CreatedAt
		if created.IsZero() {
			created = s.now()
		}
		_, err := tx.ExecContext(ctx, `INSERT INTO messages
			(pair_id, slack_ts, slack_file_id, discord_message_id, discord_channel_id, part_index, has_text, origin, origin_user_id, src_hash, created_at)
			VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
			p.PairID, nullable(p.SlackTS), nullable(p.SlackFileID), p.DiscordMessageID, p.DiscordChannelID,
			p.PartIndex, !p.FilesOnly, string(p.Origin), p.OriginUserID, p.SrcHash, created.Unix())
		if err != nil {
			return fmt.Errorf("saving part %d: %w", p.PartIndex, err)
		}
	}
	return tx.Commit()
}

// ReplaceParts swaps the stored parts of a message for a new set, used when
// an edit changes the number of parts.
func (s *Store) ReplaceParts(ctx context.Context, old []Part, parts []Part) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := deleteParts(ctx, tx, old); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	return s.SaveParts(ctx, parts)
}

// DeleteParts forgets a bridged message.
func (s *Store) DeleteParts(ctx context.Context, parts []Part) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := deleteParts(ctx, tx, parts); err != nil {
		return err
	}
	return tx.Commit()
}

func deleteParts(ctx context.Context, tx *sql.Tx, parts []Part) error {
	for _, p := range parts {
		_, err := tx.ExecContext(ctx, `DELETE FROM messages WHERE pair_id = ? AND origin = ? AND discord_message_id = ? AND part_index = ?
			AND COALESCE(slack_ts, '') = ? AND COALESCE(slack_file_id, '') = ?`,
			p.PairID, string(p.Origin), p.DiscordMessageID, p.PartIndex, p.SlackTS, p.SlackFileID)
		if err != nil {
			return err
		}
	}
	return nil
}

// UpdateHash records the new content hash after an edit.
func (s *Store) UpdateHash(ctx context.Context, parts []Part, hash string) error {
	for _, p := range parts {
		_, err := s.db.ExecContext(ctx, `UPDATE messages SET src_hash = ? WHERE pair_id = ? AND origin = ? AND discord_message_id = ? AND part_index = ?`,
			hash, p.PairID, string(p.Origin), p.DiscordMessageID, p.PartIndex)
		if err != nil {
			return err
		}
	}
	return nil
}

const partCols = `pair_id, COALESCE(slack_ts, ''), COALESCE(slack_file_id, ''), discord_message_id, discord_channel_id, part_index, has_text, origin, origin_user_id, src_hash, created_at`

func (s *Store) queryParts(ctx context.Context, q string, args ...any) ([]Part, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT `+partCols+` FROM messages WHERE `+q+` ORDER BY part_index`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Part
	for rows.Next() {
		var p Part
		var origin string
		var created int64
		var hasText bool
		if err := rows.Scan(&p.PairID, &p.SlackTS, &p.SlackFileID, &p.DiscordMessageID, &p.DiscordChannelID,
			&p.PartIndex, &hasText, &origin, &p.OriginUserID, &p.SrcHash, &created); err != nil {
			return nil, err
		}
		p.Origin = Origin(origin)
		p.FilesOnly = !hasText
		p.CreatedAt = time.Unix(created, 0)
		out = append(out, p)
	}
	return out, rows.Err()
}

// MessageBySlack returns every part of the bridged message that the Slack
// message ts belongs to, whichever side it was first posted on. It returns
// nil when the bridge has never seen ts.
func (s *Store) MessageBySlack(ctx context.Context, pairID, ts string) ([]Part, error) {
	parts, err := s.queryParts(ctx, `pair_id = ? AND slack_ts = ?`, pairID, ts)
	if err != nil || len(parts) == 0 {
		return nil, err
	}
	if parts[0].Origin == OriginDiscord {
		return s.queryParts(ctx, `pair_id = ? AND origin = 'discord' AND discord_message_id = ?`, pairID, parts[0].DiscordMessageID)
	}
	return parts, nil
}

// MessageByDiscord is MessageBySlack for a Discord message ID.
func (s *Store) MessageByDiscord(ctx context.Context, pairID, id string) ([]Part, error) {
	parts, err := s.queryParts(ctx, `pair_id = ? AND discord_message_id = ?`, pairID, id)
	if err != nil || len(parts) == 0 {
		return nil, err
	}
	if parts[0].Origin == OriginSlack {
		return s.queryParts(ctx, `pair_id = ? AND origin = 'slack' AND slack_ts = ?`, pairID, parts[0].SlackTS)
	}
	return parts, nil
}

// KnownSlack reports whether ts is any part of any bridged message: the echo
// and redelivery check.
func (s *Store) KnownSlack(ctx context.Context, pairID, ts string) (bool, error) {
	var n int
	err := s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM messages WHERE pair_id = ? AND slack_ts = ?`, pairID, ts).Scan(&n)
	return n > 0, err
}

// KnownDiscord is KnownSlack for a Discord message ID.
func (s *Store) KnownDiscord(ctx context.Context, pairID, id string) (bool, error) {
	var n int
	err := s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM messages WHERE pair_id = ? AND discord_message_id = ?`, pairID, id).Scan(&n)
	return n > 0, err
}

// Thread is a mapped thread.
type Thread struct {
	PairID          string
	SlackThreadTS   string
	DiscordThreadID string
}

// SaveThread records a thread mapping. Saving the same mapping twice is fine.
func (s *Store) SaveThread(ctx context.Context, t Thread) error {
	_, err := s.db.ExecContext(ctx, `INSERT INTO threads (pair_id, slack_thread_ts, discord_thread_id) VALUES (?, ?, ?)
		ON CONFLICT DO NOTHING`, t.PairID, t.SlackThreadTS, t.DiscordThreadID)
	return err
}

// ThreadBySlack finds the Discord thread for a Slack thread_ts.
func (s *Store) ThreadBySlack(ctx context.Context, pairID, ts string) (Thread, bool, error) {
	return s.thread(ctx, `pair_id = ? AND slack_thread_ts = ?`, pairID, ts)
}

// ThreadByDiscord finds the Slack thread for a Discord thread ID. When
// several Slack threads feed one Discord thread, it returns the earliest,
// which is the one on the message's first part.
func (s *Store) ThreadByDiscord(ctx context.Context, pairID, id string) (Thread, bool, error) {
	return s.thread(ctx, `pair_id = ? AND discord_thread_id = ? ORDER BY slack_thread_ts LIMIT 1`, pairID, id)
}

// SetFileShareTS records the ts of the message that shares an uploaded
// file, once Slack reports it. It reports whether a part was waiting for it.
func (s *Store) SetFileShareTS(ctx context.Context, fileID, ts string) (bool, error) {
	res, err := s.db.ExecContext(ctx, `UPDATE messages SET slack_ts = ? WHERE slack_file_id = ? AND slack_ts IS NULL`, ts, fileID)
	if err != nil {
		return false, err
	}
	n, _ := res.RowsAffected()
	return n > 0, nil
}

func (s *Store) thread(ctx context.Context, where string, args ...any) (Thread, bool, error) {
	var t Thread
	err := s.db.QueryRowContext(ctx, `SELECT pair_id, slack_thread_ts, discord_thread_id FROM threads WHERE `+where, args...).
		Scan(&t.PairID, &t.SlackThreadTS, &t.DiscordThreadID)
	if errors.Is(err, sql.ErrNoRows) {
		return t, false, nil
	}
	return t, err == nil, err
}

// Reaction is one person's reaction on one side.
type Reaction struct {
	PairID         string
	SlackTS        string // the Slack ts of the message's first part
	Emoji          string // canonical Unicode emoji, or the custom emoji's name
	SourcePlatform string
	SourceUserID   string
}

// AddReaction records a reaction and returns how many people on that
// platform now have that emoji on that message. A repeated add returns the
// same count, so the caller mirrors only when the count becomes 1.
func (s *Store) AddReaction(ctx context.Context, r Reaction) (added bool, count int, err error) {
	res, err := s.db.ExecContext(ctx, `INSERT INTO reactions (pair_id, slack_ts, emoji, source_platform, source_user_id)
		VALUES (?, ?, ?, ?, ?) ON CONFLICT DO NOTHING`, r.PairID, r.SlackTS, r.Emoji, r.SourcePlatform, r.SourceUserID)
	if err != nil {
		return false, 0, err
	}
	n, _ := res.RowsAffected()
	count, err = s.reactionCount(ctx, r)
	return n > 0, count, err
}

// RemoveReaction forgets a reaction and returns how many remain.
func (s *Store) RemoveReaction(ctx context.Context, r Reaction) (removed bool, remaining int, err error) {
	res, err := s.db.ExecContext(ctx, `DELETE FROM reactions WHERE pair_id = ? AND slack_ts = ? AND emoji = ? AND source_platform = ? AND source_user_id = ?`,
		r.PairID, r.SlackTS, r.Emoji, r.SourcePlatform, r.SourceUserID)
	if err != nil {
		return false, 0, err
	}
	n, _ := res.RowsAffected()
	remaining, err = s.reactionCount(ctx, r)
	return n > 0, remaining, err
}

func (s *Store) reactionCount(ctx context.Context, r Reaction) (int, error) {
	var n int
	err := s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM reactions WHERE pair_id = ? AND slack_ts = ? AND emoji = ? AND source_platform = ?`,
		r.PairID, r.SlackTS, r.Emoji, r.SourcePlatform).Scan(&n)
	return n, err
}

// Link is a Slack account linked to a Discord account by its owner.
type Link struct {
	SlackUserID   string
	DiscordUserID string
	LinkedAt      time.Time
}

// SaveLink links two accounts, replacing any earlier link of either.
func (s *Store) SaveLink(ctx context.Context, slackID, discordID string) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err := tx.ExecContext(ctx, `DELETE FROM user_links WHERE slack_user_id = ? OR discord_user_id = ?`, slackID, discordID); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO user_links (slack_user_id, discord_user_id, linked_at) VALUES (?, ?, ?)`,
		slackID, discordID, s.now().Unix()); err != nil {
		return err
	}
	return tx.Commit()
}

// RemoveLink unlinks a Slack user. It reports whether a link existed.
func (s *Store) RemoveLink(ctx context.Context, slackID string) (bool, error) {
	res, err := s.db.ExecContext(ctx, `DELETE FROM user_links WHERE slack_user_id = ?`, slackID)
	if err != nil {
		return false, err
	}
	n, _ := res.RowsAffected()
	return n > 0, nil
}

// Links returns every link.
func (s *Store) Links(ctx context.Context) ([]Link, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT slack_user_id, discord_user_id, linked_at FROM user_links`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Link
	for rows.Next() {
		var l Link
		var at int64
		if err := rows.Scan(&l.SlackUserID, &l.DiscordUserID, &at); err != nil {
			return nil, err
		}
		l.LinkedAt = time.Unix(at, 0)
		out = append(out, l)
	}
	return out, rows.Err()
}

// ErrCodeInvalid is returned for an unknown, used or expired link code.
var ErrCodeInvalid = errors.New("link code is invalid or has expired")

const codeAlphabet = "ABCDEFGHJKLMNPQRSTUVWXYZ23456789" // no 0/O, 1/I

// NewLinkCode issues a one-time code for a Slack user, replacing any code
// they already had.
func (s *Store) NewLinkCode(ctx context.Context, slackID string, ttl time.Duration, rnd func(max *big.Int) (*big.Int, error)) (string, error) {
	var b strings.Builder
	for i := 0; i < 6; i++ {
		n, err := rnd(big.NewInt(int64(len(codeAlphabet))))
		if err != nil {
			return "", err
		}
		b.WriteByte(codeAlphabet[n.Int64()])
	}
	code := b.String()
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return "", err
	}
	defer tx.Rollback()
	now := s.now()
	if _, err := tx.ExecContext(ctx, `DELETE FROM link_codes WHERE slack_user_id = ? OR expires_at < ?`, slackID, now.Unix()); err != nil {
		return "", err
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO link_codes (code, slack_user_id, expires_at) VALUES (?, ?, ?)`,
		code, slackID, now.Add(ttl).Unix()); err != nil {
		return "", err
	}
	return code, tx.Commit()
}

// RedeemLinkCode consumes a code and returns the Slack user it was issued to.
func (s *Store) RedeemLinkCode(ctx context.Context, code string) (string, error) {
	code = strings.ToUpper(strings.TrimSpace(code))
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return "", err
	}
	defer tx.Rollback()
	var slackID string
	var exp int64
	err = tx.QueryRowContext(ctx, `SELECT slack_user_id, expires_at FROM link_codes WHERE code = ?`, code).Scan(&slackID, &exp)
	if errors.Is(err, sql.ErrNoRows) {
		return "", ErrCodeInvalid
	}
	if err != nil {
		return "", err
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM link_codes WHERE code = ?`, code); err != nil {
		return "", err
	}
	if err := tx.Commit(); err != nil {
		return "", err
	}
	if s.now().Unix() > exp {
		return "", ErrCodeInvalid
	}
	return slackID, nil
}

// StandinRole is a Discord role standing in for a Slack-only user.
type StandinRole struct {
	SlackUserID   string
	DiscordRoleID string
	RoleName      string
}

// StandinRoles returns every stand-in role.
func (s *Store) StandinRoles(ctx context.Context) ([]StandinRole, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT slack_user_id, discord_role_id, role_name FROM standin_roles`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []StandinRole
	for rows.Next() {
		var r StandinRole
		if err := rows.Scan(&r.SlackUserID, &r.DiscordRoleID, &r.RoleName); err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// SaveStandinRole inserts or updates a stand-in role.
func (s *Store) SaveStandinRole(ctx context.Context, r StandinRole) error {
	_, err := s.db.ExecContext(ctx, `INSERT INTO standin_roles (slack_user_id, discord_role_id, role_name) VALUES (?, ?, ?)
		ON CONFLICT (slack_user_id) DO UPDATE SET discord_role_id = excluded.discord_role_id, role_name = excluded.role_name`,
		r.SlackUserID, r.DiscordRoleID, r.RoleName)
	return err
}

// DeleteStandinRole forgets a stand-in role.
func (s *Store) DeleteStandinRole(ctx context.Context, slackID string) error {
	_, err := s.db.ExecContext(ctx, `DELETE FROM standin_roles WHERE slack_user_id = ?`, slackID)
	return err
}

// Cursor is the last event handled on each side of a pair.
type Cursor struct {
	SlackTS          string
	DiscordMessageID string
}

// Cursor returns the pair's cursor; ok is false when none was ever saved.
func (s *Store) Cursor(ctx context.Context, pairID string) (c Cursor, ok bool, err error) {
	err = s.db.QueryRowContext(ctx, `SELECT last_slack_ts, last_discord_message_id FROM cursors WHERE pair_id = ?`, pairID).
		Scan(&c.SlackTS, &c.DiscordMessageID)
	if errors.Is(err, sql.ErrNoRows) {
		return c, false, nil
	}
	return c, err == nil, err
}

// AdvanceSlackCursor moves the Slack cursor forward; it never moves back.
func (s *Store) AdvanceSlackCursor(ctx context.Context, pairID, ts string) error {
	cur, _, err := s.Cursor(ctx, pairID)
	if err != nil {
		return err
	}
	if CompareSlackTS(ts, cur.SlackTS) <= 0 {
		return nil
	}
	_, err = s.db.ExecContext(ctx, `INSERT INTO cursors (pair_id, last_slack_ts) VALUES (?, ?)
		ON CONFLICT (pair_id) DO UPDATE SET last_slack_ts = excluded.last_slack_ts`, pairID, ts)
	return err
}

// AdvanceDiscordCursor moves the Discord cursor forward; it never moves back.
func (s *Store) AdvanceDiscordCursor(ctx context.Context, pairID, id string) error {
	cur, _, err := s.Cursor(ctx, pairID)
	if err != nil {
		return err
	}
	if CompareSnowflake(id, cur.DiscordMessageID) <= 0 {
		return nil
	}
	_, err = s.db.ExecContext(ctx, `INSERT INTO cursors (pair_id, last_discord_message_id) VALUES (?, ?)
		ON CONFLICT (pair_id) DO UPDATE SET last_discord_message_id = excluded.last_discord_message_id`, pairID, id)
	return err
}

// CompareSlackTS orders Slack timestamps ("1700000000.000100"); "" sorts first.
func CompareSlackTS(a, b string) int {
	ai, af, _ := strings.Cut(a, ".")
	bi, bf, _ := strings.Cut(b, ".")
	if c := compareDigits(ai, bi); c != 0 {
		return c
	}
	for len(af) < len(bf) {
		af += "0"
	}
	for len(bf) < len(af) {
		bf += "0"
	}
	return strings.Compare(af, bf)
}

// CompareSnowflake orders Discord IDs; "" sorts first.
func CompareSnowflake(a, b string) int { return compareDigits(a, b) }

func compareDigits(a, b string) int {
	a, b = strings.TrimLeft(a, "0"), strings.TrimLeft(b, "0")
	if len(a) != len(b) {
		if len(a) < len(b) {
			return -1
		}
		return 1
	}
	return strings.Compare(a, b)
}

func nullable(s string) any {
	if s == "" {
		return nil
	}
	return s
}
