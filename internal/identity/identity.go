// Package identity knows who is who: Slack and Discord display names and
// avatars, account links, and the Discord roles that stand in for Slack-only
// users. It resolves mentions in both directions.
package identity

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"log/slog"
	"math/big"
	"strings"
	"sync"
	"time"

	"bridge/internal/config"
	"bridge/internal/store"
)

// SlackUser is what the bridge needs to know about a Slack user.
type SlackUser struct {
	ID        string
	Name      string // display name, falling back to real name, then username
	AvatarURL string
	IsBot     bool
	Deleted   bool
}

// DiscordMember is what the bridge needs to know about a Discord member.
type DiscordMember struct {
	ID         string
	Nick       string // server nickname
	GlobalName string // display name
	Username   string
	AvatarURL  string // server avatar if set, else user avatar
	IsBot      bool
}

// DisplayName is the name Discord shows for the member in the server.
func (m DiscordMember) DisplayName() string {
	switch {
	case m.Nick != "":
		return m.Nick
	case m.GlobalName != "":
		return m.GlobalName
	}
	return m.Username
}

// SlackDirectory looks up Slack users and channel membership.
type SlackDirectory interface {
	User(ctx context.Context, id string) (SlackUser, error)
	ChannelMembers(ctx context.Context, channel string) ([]string, error)
}

// DiscordDirectory looks up Discord members, roles, channels and emoji,
// normally from the gateway's cached state.
type DiscordDirectory interface {
	Member(id string) (DiscordMember, bool)
	Members() []DiscordMember
	RoleName(id string) (string, bool)
	ChannelName(id string) (string, bool)
	// Emoji returns a custom emoji of the server as "<:name:id>".
	Emoji(name string) (string, bool)
}

// RoleAPI manages stand-in roles on Discord.
type RoleAPI interface {
	CreateRole(ctx context.Context, name string) (id string, err error)
	RenameRole(ctx context.Context, id, name string) error
	DeleteRole(ctx context.Context, id string) error
	// RoleCount is the number of roles in the server now.
	RoleCount(ctx context.Context) (int, error)
	RoleExists(id string) bool
}

// Directory is the shared identity state for the whole bridge.
type Directory struct {
	cfg     config.Config
	store   *store.Store
	slack   SlackDirectory
	discord DiscordDirectory
	roles   RoleAPI
	log     *slog.Logger

	mu           sync.RWMutex
	slackUsers   map[string]cachedUser
	slackToDisc  map[string]string // linked accounts
	discToSlack  map[string]string
	standin      map[string]string // slack user -> role ID
	standinRoles map[string]string // role ID -> slack user

	syncReq chan struct{}
}

type cachedUser struct {
	u       SlackUser
	fetched time.Time
}

const userCacheTTL = 6 * time.Hour

// New builds a Directory. Call Load before use.
func New(cfg config.Config, st *store.Store, slack SlackDirectory, discord DiscordDirectory, roles RoleAPI, log *slog.Logger) *Directory {
	return &Directory{
		cfg: cfg, store: st, slack: slack, discord: discord, roles: roles, log: log,
		slackUsers:   map[string]cachedUser{},
		slackToDisc:  map[string]string{},
		discToSlack:  map[string]string{},
		standin:      map[string]string{},
		standinRoles: map[string]string{},
		syncReq:      make(chan struct{}, 1),
	}
}

// SetDiscord installs the Discord side once its session exists.
func (d *Directory) SetDiscord(dir DiscordDirectory, roles RoleAPI) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.discord, d.roles = dir, roles
}

// SetSlack installs the Slack side once its client exists.
func (d *Directory) SetSlack(dir SlackDirectory) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.slack = dir
}

// Load reads links and stand-in roles from the store.
func (d *Directory) Load(ctx context.Context) error {
	links, err := d.store.Links(ctx)
	if err != nil {
		return err
	}
	roles, err := d.store.StandinRoles(ctx)
	if err != nil {
		return err
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	d.slackToDisc, d.discToSlack = map[string]string{}, map[string]string{}
	for _, l := range links {
		d.slackToDisc[l.SlackUserID] = l.DiscordUserID
		d.discToSlack[l.DiscordUserID] = l.SlackUserID
	}
	d.standin, d.standinRoles = map[string]string{}, map[string]string{}
	for _, r := range roles {
		d.standin[r.SlackUserID] = r.DiscordRoleID
		d.standinRoles[r.DiscordRoleID] = r.SlackUserID
	}
	return nil
}

// SlackUser returns a Slack user, cached.
func (d *Directory) SlackUser(ctx context.Context, id string) (SlackUser, error) {
	d.mu.RLock()
	c, ok := d.slackUsers[id]
	slack := d.slack
	d.mu.RUnlock()
	if ok && time.Since(c.fetched) < userCacheTTL {
		return c.u, nil
	}
	if slack == nil {
		return SlackUser{ID: id, Name: id}, errors.New("slack directory not ready")
	}
	u, err := slack.User(ctx, id)
	if err != nil {
		if ok {
			return c.u, nil // stale beats nothing
		}
		return SlackUser{ID: id, Name: id}, err
	}
	d.mu.Lock()
	d.slackUsers[id] = cachedUser{u: u, fetched: time.Now()}
	d.mu.Unlock()
	return u, nil
}

// SlackUserChanged refreshes a cached user after Slack's user_change event.
func (d *Directory) SlackUserChanged(u SlackUser) {
	d.mu.Lock()
	_, known := d.slackUsers[u.ID]
	d.slackUsers[u.ID] = cachedUser{u: u, fetched: time.Now()}
	_, hasRole := d.standin[u.ID]
	d.mu.Unlock()
	if known || hasRole {
		d.RequestSync()
	}
}

// LinkedDiscord returns the Discord account linked to a Slack user.
func (d *Directory) LinkedDiscord(slackID string) (string, bool) {
	d.mu.RLock()
	defer d.mu.RUnlock()
	id, ok := d.slackToDisc[slackID]
	return id, ok
}

// LinkedSlack returns the Slack account linked to a Discord user.
func (d *Directory) LinkedSlack(discordID string) (string, bool) {
	d.mu.RLock()
	defer d.mu.RUnlock()
	id, ok := d.discToSlack[discordID]
	return id, ok
}

// StandinSlackUser returns the Slack user a stand-in role stands for.
func (d *Directory) StandinSlackUser(roleID string) (string, bool) {
	d.mu.RLock()
	defer d.mu.RUnlock()
	id, ok := d.standinRoles[roleID]
	return id, ok
}

func (d *Directory) standinRole(slackID string) (string, bool) {
	d.mu.RLock()
	defer d.mu.RUnlock()
	id, ok := d.standin[slackID]
	return id, ok
}

// --- linking ---

// LinkCodeTTL is how long a /bridge-link code stays valid.
const LinkCodeTTL = 10 * time.Minute

// StartLink issues a one-time code for a Slack user.
func (d *Directory) StartLink(ctx context.Context, slackID string) (string, error) {
	return d.store.NewLinkCode(ctx, slackID, LinkCodeTTL, func(max *big.Int) (*big.Int, error) { return rand.Int(rand.Reader, max) })
}

// CompleteLink redeems a code for a Discord user and links the accounts.
// It returns the Slack user's name for the confirmation message.
func (d *Directory) CompleteLink(ctx context.Context, code, discordID string) (string, error) {
	slackID, err := d.store.RedeemLinkCode(ctx, code)
	if err != nil {
		return "", err
	}
	if err := d.store.SaveLink(ctx, slackID, discordID); err != nil {
		return "", err
	}
	if err := d.Load(ctx); err != nil {
		return "", err
	}
	d.RequestSync() // drops the now-unneeded stand-in role
	u, _ := d.SlackUser(ctx, slackID)
	return u.Name, nil
}

// Unlink removes a Slack user's link.
func (d *Directory) Unlink(ctx context.Context, slackID string) (bool, error) {
	ok, err := d.store.RemoveLink(ctx, slackID)
	if err != nil {
		return false, err
	}
	if err := d.Load(ctx); err != nil {
		return ok, err
	}
	d.RequestSync()
	return ok, nil
}

// --- stand-in roles ---

// maxRoles is Discord's per-server role limit; a few are kept free for the
// server's own use.
const (
	maxRoles      = 250
	reservedRoles = 10
	maxRoleName   = 100
)

// RequestSync asks the sync loop to reconcile stand-in roles soon.
func (d *Directory) RequestSync() {
	select {
	case d.syncReq <- struct{}{}:
	default:
	}
}

// RunSync reconciles stand-in roles now and whenever RequestSync is called,
// until ctx ends.
func (d *Directory) RunSync(ctx context.Context) {
	if !d.cfg.Options.StandinRoles {
		return
	}
	d.RequestSync()
	for {
		select {
		case <-ctx.Done():
			return
		case <-d.syncReq:
			if err := d.SyncStandins(ctx); err != nil {
				d.log.Error("stand-in role sync failed", "err", err)
			}
			// Coalesce bursts of member events.
			select {
			case <-ctx.Done():
				return
			case <-time.After(2 * time.Second):
			}
		}
	}
}

// StandinName is the role name for a Slack user.
func (d *Directory) StandinName(name string) string {
	n := fmt.Sprintf(d.cfg.Options.StandinRoleFormat, strings.TrimSpace(name))
	if r := []rune(n); len(r) > maxRoleName {
		n = string(r[:maxRoleName])
	}
	return n
}

// SyncStandins makes the stand-in roles match the human, unlinked members of
// every bridged Slack channel.
func (d *Directory) SyncStandins(ctx context.Context) error {
	d.mu.RLock()
	slack, roles := d.slack, d.roles
	d.mu.RUnlock()
	if slack == nil || roles == nil {
		return nil
	}
	want := map[string]string{} // slack ID -> role name
	for _, p := range d.cfg.Pairs {
		members, err := slack.ChannelMembers(ctx, p.SlackChannel)
		if err != nil {
			return fmt.Errorf("listing members of %s: %w", p.SlackChannel, err)
		}
		for _, id := range members {
			if _, linked := d.LinkedDiscord(id); linked {
				continue
			}
			u, err := d.SlackUser(ctx, id)
			if err != nil {
				d.log.Warn("slack user lookup failed", "user", id, "err", err)
				continue
			}
			if u.IsBot || u.Deleted {
				continue
			}
			want[id] = d.StandinName(u.Name)
		}
	}
	have, err := d.store.StandinRoles(ctx)
	if err != nil {
		return err
	}
	byUser := map[string]store.StandinRole{}
	for _, r := range have {
		byUser[r.SlackUserID] = r
	}
	// Remove roles no longer wanted.
	for _, r := range have {
		if _, ok := want[r.SlackUserID]; ok && roles.RoleExists(r.DiscordRoleID) {
			continue
		}
		if roles.RoleExists(r.DiscordRoleID) {
			if err := roles.DeleteRole(ctx, r.DiscordRoleID); err != nil {
				d.log.Warn("could not delete stand-in role", "role", r.RoleName, "err", err)
				continue
			}
		}
		if err := d.store.DeleteStandinRole(ctx, r.SlackUserID); err != nil {
			return err
		}
		delete(byUser, r.SlackUserID)
	}
	count, err := roles.RoleCount(ctx)
	if err != nil {
		return err
	}
	capped := false
	for id, name := range want {
		if r, ok := byUser[id]; ok {
			if r.RoleName != name {
				if err := roles.RenameRole(ctx, r.DiscordRoleID, name); err != nil {
					d.log.Warn("could not rename stand-in role", "role", r.RoleName, "err", err)
					continue
				}
				r.RoleName = name
				if err := d.store.SaveStandinRole(ctx, r); err != nil {
					return err
				}
			}
			continue
		}
		if count >= maxRoles-reservedRoles {
			capped = true
			continue
		}
		roleID, err := roles.CreateRole(ctx, name)
		if err != nil {
			d.log.Warn("could not create stand-in role", "name", name, "err", err)
			continue
		}
		count++
		if err := d.store.SaveStandinRole(ctx, store.StandinRole{SlackUserID: id, DiscordRoleID: roleID, RoleName: name}); err != nil {
			return err
		}
	}
	if capped {
		d.log.Warn("Discord role limit reached: some Slack users have no stand-in role and are mentioned as plain text", "limit", maxRoles)
	}
	return d.Load(ctx)
}
