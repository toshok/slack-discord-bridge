package identity

import (
	"context"
	"strings"
	"time"

	"bridge/internal/config"
)

// Resolver resolves mentions for one channel pair. It implements
// router.Resolver.
type Resolver struct {
	Dir  *Directory
	Pair config.Pair
}

func (r Resolver) ctx() (context.Context, context.CancelFunc) {
	return context.WithTimeout(context.Background(), 5*time.Second)
}

// SlackUserName is a Slack user's display name.
func (r Resolver) SlackUserName(id string) string {
	ctx, cancel := r.ctx()
	defer cancel()
	u, _ := r.Dir.SlackUser(ctx, id)
	return u.Name
}

// SlackUser renders a Slack user mention for Discord. A linked user becomes
// a real Discord mention; a Slack-only user becomes their stand-in role,
// which Discord shows as a highlighted "@alice (slack)" but which pings no
// one; anyone else becomes plain "@name".
func (r Resolver) SlackUser(id, label string) (string, string) {
	if d, ok := r.Dir.LinkedDiscord(id); ok {
		return "<@" + d + ">", d
	}
	if role, ok := r.Dir.standinRole(id); ok {
		return "<@&" + role + ">", ""
	}
	if label != "" {
		return "@" + label, ""
	}
	return "@" + r.SlackUserName(id), ""
}

// SlackChannel renders a Slack channel mention for Discord.
func (r Resolver) SlackChannel(id, label string) string {
	for _, p := range r.Dir.cfg.Pairs {
		if p.SlackChannel == id {
			return "<#" + p.DiscordChannel + ">"
		}
	}
	if label != "" {
		return "#" + label
	}
	return "#channel"
}

// SlackUsergroup renders a Slack user group mention for Discord.
func (r Resolver) SlackUsergroup(id, label string) string {
	if label == "" {
		return "@group"
	}
	if !strings.HasPrefix(label, "@") {
		label = "@" + label
	}
	return label
}

// DiscordMemberByName finds the single Discord member with that nickname,
// display name or username, ignoring case.
func (r Resolver) DiscordMemberByName(name string) (string, bool) {
	r.Dir.mu.RLock()
	dir := r.Dir.discord
	r.Dir.mu.RUnlock()
	if dir == nil || name == "" {
		return "", false
	}
	found := ""
	for _, m := range dir.Members() {
		if m.IsBot {
			continue
		}
		if strings.EqualFold(m.Nick, name) || strings.EqualFold(m.GlobalName, name) || strings.EqualFold(m.Username, name) {
			if found != "" && found != m.ID {
				return "", false // ambiguous: leave as text
			}
			found = m.ID
		}
	}
	return found, found != ""
}

// DiscordEmoji finds a server custom emoji by name.
func (r Resolver) DiscordEmoji(name string) (string, bool) {
	r.Dir.mu.RLock()
	dir := r.Dir.discord
	r.Dir.mu.RUnlock()
	if dir == nil {
		return "", false
	}
	return dir.Emoji(name)
}

// DiscordUser renders a Discord user mention for Slack.
func (r Resolver) DiscordUser(id string) string {
	if s, ok := r.Dir.LinkedSlack(id); ok {
		return "<@" + s + ">"
	}
	r.Dir.mu.RLock()
	dir := r.Dir.discord
	r.Dir.mu.RUnlock()
	if dir != nil {
		if m, ok := dir.Member(id); ok {
			return "@" + escapeSlack(m.DisplayName())
		}
	}
	return "@unknown-user"
}

// DiscordRole renders a Discord role mention for Slack: a stand-in role
// becomes a real Slack mention of the person it stands for.
func (r Resolver) DiscordRole(id string) string {
	if s, ok := r.Dir.StandinSlackUser(id); ok {
		return "<@" + s + ">"
	}
	r.Dir.mu.RLock()
	dir := r.Dir.discord
	r.Dir.mu.RUnlock()
	if dir != nil {
		if name, ok := dir.RoleName(id); ok {
			return "@" + escapeSlack(name)
		}
	}
	return "@role"
}

// DiscordChannel renders a Discord channel mention for Slack.
func (r Resolver) DiscordChannel(id string) string {
	for _, p := range r.Dir.cfg.Pairs {
		if p.DiscordChannel == id {
			return "<#" + p.SlackChannel + ">"
		}
	}
	r.Dir.mu.RLock()
	dir := r.Dir.discord
	r.Dir.mu.RUnlock()
	if dir != nil {
		if name, ok := dir.ChannelName(id); ok {
			return "#" + escapeSlack(name)
		}
	}
	return "#channel"
}

func escapeSlack(s string) string {
	return strings.NewReplacer("&", "&amp;", "<", "&lt;", ">", "&gt;").Replace(s)
}
