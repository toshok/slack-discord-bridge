package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"sort"
	"strings"
	"time"

	"github.com/bwmarrin/discordgo"

	"bridge/internal/config"
	"bridge/internal/discordside"
	"bridge/internal/store"
)

// RequiredSlackScopes are the bot scopes the bridge uses.
var RequiredSlackScopes = []string{
	"channels:history", "groups:history", "channels:read", "groups:read",
	"chat:write", "chat:write.customize", "users:read",
	"files:read", "files:write", "reactions:read", "reactions:write", "commands",
}

type checker struct {
	failed bool
	out    io.Writer
}

func (c *checker) ok(format string, a ...any) { fmt.Fprintf(c.out, "  ok    "+format+"\n", a...) }
func (c *checker) fail(format string, a ...any) {
	c.failed = true
	fmt.Fprintf(c.out, "  FAIL  "+format+"\n", a...)
}
func (c *checker) warn(format string, a ...any) { fmt.Fprintf(c.out, "  warn  "+format+"\n", a...) }

func check(cfg config.Config) int {
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	c := &checker{out: os.Stdout}
	fmt.Println("Slack")
	checkSlack(ctx, cfg, c)
	fmt.Println("Discord")
	checkDiscord(ctx, cfg, c)
	if c.failed {
		fmt.Println("\nSome checks failed. See README.md for setup steps.")
		return 1
	}
	fmt.Println("\nAll checks passed.")
	return 0
}

func slackCall(ctx context.Context, token, method string, form url.Values, out any) (http.Header, error) {
	req, _ := http.NewRequestWithContext(ctx, http.MethodPost, "https://slack.com/api/"+method, strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Authorization", "Bearer "+token)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		var ue *url.Error
		if ok := asURLError(err, &ue); ok {
			return nil, fmt.Errorf("%s: %v", method, ue.Err)
		}
		return nil, err
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	var base struct {
		OK    bool   `json:"ok"`
		Error string `json:"error"`
	}
	json.Unmarshal(body, &base)
	if !base.OK {
		return resp.Header, fmt.Errorf("%s: %s", method, base.Error)
	}
	if out != nil {
		json.Unmarshal(body, out)
	}
	return resp.Header, nil
}

func asURLError(err error, target **url.Error) bool {
	ue, ok := err.(*url.Error)
	if ok {
		*target = ue
	}
	return ok
}

func checkSlack(ctx context.Context, cfg config.Config, c *checker) {
	var auth struct {
		Team   string `json:"team"`
		User   string `json:"user"`
		UserID string `json:"user_id"`
		BotID  string `json:"bot_id"`
	}
	hdr, err := slackCall(ctx, cfg.Secrets.SlackBotToken, "auth.test", nil, &auth)
	if err != nil {
		c.fail("SLACK_BOT_TOKEN is not valid (%v)", err)
		return
	}
	c.ok("bot token valid: @%s in workspace %q", auth.User, auth.Team)
	have := map[string]bool{}
	for _, s := range strings.Split(hdr.Get("X-OAuth-Scopes"), ",") {
		have[strings.TrimSpace(s)] = true
	}
	var missing []string
	for _, s := range RequiredSlackScopes {
		if !have[s] {
			missing = append(missing, s)
		}
	}
	if len(missing) > 0 {
		c.fail("missing bot scopes: %s (add them in OAuth & Permissions, then reinstall the app)", strings.Join(missing, ", "))
	} else {
		c.ok("all %d bot scopes granted", len(RequiredSlackScopes))
	}
	if _, err := slackCall(ctx, cfg.Secrets.SlackAppToken, "apps.connections.open", nil, nil); err != nil {
		c.fail("SLACK_APP_TOKEN cannot open a Socket Mode connection (%v): enable Socket Mode and use an app-level token with connections:write", err)
	} else {
		c.ok("app token can open Socket Mode connections")
	}
	for _, p := range cfg.Pairs {
		var info struct {
			Channel struct {
				Name     string `json:"name"`
				IsMember bool   `json:"is_member"`
				Archived bool   `json:"is_archived"`
			} `json:"channel"`
		}
		if _, err := slackCall(ctx, cfg.Secrets.SlackBotToken, "conversations.info", url.Values{"channel": {p.SlackChannel}}, &info); err != nil {
			c.fail("pair %s: channel %s not readable (%v)", p.Name, p.SlackChannel, err)
			continue
		}
		switch {
		case info.Channel.Archived:
			c.fail("pair %s: #%s is archived", p.Name, info.Channel.Name)
		case !info.Channel.IsMember:
			c.fail("pair %s: the bot is not a member of #%s: run /invite @%s in it", p.Name, info.Channel.Name, auth.User)
		default:
			c.ok("pair %s: bot is a member of #%s", p.Name, info.Channel.Name)
		}
	}
}

// Application flags that report enabled privileged intents.
const (
	appFlagGuildMembers        = 1 << 14
	appFlagGuildMembersLimited = 1 << 15
	appFlagMessageContent      = 1 << 18
	appFlagMessageContentLtd   = 1 << 19
)

func checkDiscord(ctx context.Context, cfg config.Config, c *checker) {
	s, err := discordgo.New("Bot " + cfg.Secrets.DiscordBotToken)
	if err != nil {
		c.fail("DISCORD_BOT_TOKEN: %v", err)
		return
	}
	opt := discordgo.WithContext(ctx)
	me, err := s.User("@me", opt)
	if err != nil {
		c.fail("DISCORD_BOT_TOKEN is not valid (%v)", cleanDiscordErr(err))
		return
	}
	c.ok("bot token valid: %s", me.Username)

	var app struct {
		Flags int64 `json:"flags"`
	}
	if body, err := s.Request("GET", discordgo.EndpointApplication("@me"), nil, opt); err != nil {
		c.warn("could not read application flags to verify intents (%v)", cleanDiscordErr(err))
	} else {
		json.Unmarshal(body, &app)
		if app.Flags&(appFlagMessageContent|appFlagMessageContentLtd) == 0 {
			c.fail("Message Content intent is off: enable it under Bot > Privileged Gateway Intents")
		} else {
			c.ok("Message Content intent enabled")
		}
		if app.Flags&(appFlagGuildMembers|appFlagGuildMembersLimited) == 0 {
			c.fail("Server Members intent is off: enable it under Bot > Privileged Gateway Intents")
		} else {
			c.ok("Server Members intent enabled")
		}
	}

	guildID := cfg.GuildID()
	guild, err := s.Guild(guildID, opt)
	if err != nil {
		c.fail("server %s not accessible: is the bot invited to it? (%v)", guildID, cleanDiscordErr(err))
		return
	}
	member, err := s.GuildMember(guildID, me.ID, opt)
	if err != nil {
		c.fail("cannot read the bot's own membership (%v)", cleanDiscordErr(err))
		return
	}
	channels, err := s.GuildChannels(guildID, opt)
	if err != nil {
		c.fail("cannot list channels (%v)", cleanDiscordErr(err))
		return
	}
	byID := map[string]*discordgo.Channel{}
	for _, ch := range channels {
		byID[ch.ID] = ch
	}
	perm := func(ch *discordgo.Channel) int64 {
		return discordside.ComputePermissions(guildID, guild.OwnerID, guild.Roles, me.ID, member.Roles, ch.PermissionOverwrites)
	}
	bridged := map[string]bool{}
	for _, p := range cfg.Pairs {
		bridged[p.DiscordChannel] = true
		ch := byID[p.DiscordChannel]
		if ch == nil {
			c.fail("pair %s: channel %s not found in %q (or the bot cannot see it)", p.Name, p.DiscordChannel, guild.Name)
			continue
		}
		if ch.Type != discordgo.ChannelTypeGuildText && ch.Type != discordgo.ChannelTypeGuildNews {
			c.fail("pair %s: #%s is not a text channel (forum channels are not supported)", p.Name, ch.Name)
		}
		if missing := discordside.MissingPermissions(perm(ch)); len(missing) > 0 {
			c.fail("pair %s: missing in #%s: %s", p.Name, ch.Name, strings.Join(missing, ", "))
		} else {
			c.ok("pair %s: all channel permissions in #%s", p.Name, ch.Name)
		}
		if _, err := s.ChannelWebhooks(ch.ID, opt); err != nil {
			c.fail("pair %s: cannot list webhooks in #%s (%v)", p.Name, ch.Name, cleanDiscordErr(err))
		} else {
			c.ok("pair %s: webhook access in #%s", p.Name, ch.Name)
		}
	}
	// The bridge must see exactly the bridged channels.
	var visible []string
	for _, ch := range channels {
		if bridged[ch.ID] || ch.Type == discordgo.ChannelTypeGuildCategory {
			continue
		}
		if perm(ch)&discordgo.PermissionViewChannel != 0 {
			visible = append(visible, "#"+ch.Name)
		}
	}
	sort.Strings(visible)
	if len(visible) > 0 {
		c.fail("the bot can see channels it does not bridge: %s. Deny View Channel for the bot's role everywhere else", strings.Join(visible, ", "))
	} else {
		c.ok("the bot sees only the bridged channel(s)")
	}
	if cfg.Options.StandinRoles {
		base := discordside.ComputePermissions(guildID, guild.OwnerID, guild.Roles, me.ID, member.Roles, nil)
		if base&discordgo.PermissionManageRoles == 0 {
			c.fail("Manage Roles is missing at server level (needed for stand-in roles, or set standin_roles = false)")
		} else {
			c.ok("Manage Roles granted for stand-in roles")
		}
		checkRolePositions(ctx, cfg, guild, member, c)
	}
	if len(guild.Roles) >= 240 {
		c.warn("the server has %d of 250 roles; stand-in roles may run out", len(guild.Roles))
	}
}

// checkRolePositions confirms the bot's highest role sits above every
// stand-in role it manages, which Discord requires to edit or delete them.
func checkRolePositions(ctx context.Context, cfg config.Config, guild *discordgo.Guild, member *discordgo.Member, c *checker) {
	top := 0
	pos := map[string]int{}
	for _, r := range guild.Roles {
		pos[r.ID] = r.Position
	}
	for _, id := range member.Roles {
		top = max(top, pos[id])
	}
	st, err := store.Open(ctx, cfg.DBPath)
	if err != nil {
		return // no database yet: no stand-in roles yet
	}
	defer st.Close()
	roles, _ := st.StandinRoles(ctx)
	for _, r := range roles {
		if p, ok := pos[r.DiscordRoleID]; ok && p >= top {
			c.fail("stand-in role %q is above the bot's highest role; move the bot's role up", r.RoleName)
			return
		}
	}
	if len(roles) > 0 {
		c.ok("bot's role is above all %d stand-in roles", len(roles))
	}
}

func cleanDiscordErr(err error) string {
	var re *discordgo.RESTError
	if e, ok := err.(*discordgo.RESTError); ok {
		re = e
	}
	if re != nil && re.Message != nil {
		return fmt.Sprintf("HTTP %d: %s", re.Response.StatusCode, re.Message.Message)
	}
	if re != nil && re.Response != nil {
		return fmt.Sprintf("HTTP %d", re.Response.StatusCode)
	}
	return err.Error()
}
