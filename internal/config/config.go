// Package config loads the bridge's TOML config file and its secrets from the
// environment, and validates both.
package config

import (
	"errors"
	"fmt"
	"os"
	"strings"
	"time"

	"github.com/BurntSushi/toml"
)

// Config is the whole bridge configuration.
type Config struct {
	DBPath     string  `toml:"db_path"`
	HealthAddr string  `toml:"health_addr"`
	LogLevel   string  `toml:"log_level"`
	Pairs      []Pair  `toml:"pair"`
	Options    Options `toml:"options"`

	Secrets Secrets `toml:"-"`
}

// Pair is one bridged Slack channel and Discord channel.
type Pair struct {
	Name           string `toml:"name"`
	SlackChannel   string `toml:"slack_channel"`
	DiscordGuild   string `toml:"discord_guild"`
	DiscordChannel string `toml:"discord_channel"`
}

// Options tune the bridge's behaviour. Every default favours making the
// bridge as invisible as possible to people on either side.
type Options struct {
	// SlackNameSuffix is appended to Slack senders' names in Discord, e.g. " (Slack)".
	SlackNameSuffix string `toml:"slack_name_suffix"`
	// DiscordNameSuffix is appended to Discord senders' names in Slack, e.g. " (Discord)".
	DiscordNameSuffix string `toml:"discord_name_suffix"`
	// NameSuffix is the plan's single-suffix form; when set it is used for
	// whichever of the two suffixes above is empty.
	NameSuffix string `toml:"name_suffix"`

	StandinRoles      bool   `toml:"standin_roles"`
	StandinRoleFormat string `toml:"standin_role_format"`
	BridgeOtherBots   bool   `toml:"bridge_other_bots"`
	// DiscordReplyMode: "quote" posts Discord inline replies top-level in Slack
	// with a one-line quote; "thread" posts them as Slack thread replies.
	DiscordReplyMode string `toml:"discord_reply_mode"`
	// SlackBroadcastMode: "thread" posts "also send to channel" replies in the
	// Discord thread only; "thread_and_channel" also posts a copy in the channel.
	SlackBroadcastMode string `toml:"slack_broadcast_mode"`
	// AddThreadMembers adds the author of a Discord message to the Discord
	// thread the bridge opens under it, so they hear about Slack replies the
	// way a Slack author hears about thread replies.
	AddThreadMembers bool `toml:"add_thread_members"`

	Catchup            bool     `toml:"catchup"`
	CatchupMaxAge      Duration `toml:"catchup_max_age"`
	CatchupMaxMessages int      `toml:"catchup_max_messages"`
}

// Secrets come only from the environment and are never logged.
type Secrets struct {
	SlackBotToken   string
	SlackAppToken   string
	DiscordBotToken string
}

// Duration is a time.Duration that decodes from a TOML string like "24h".
type Duration struct{ time.Duration }

func (d *Duration) UnmarshalText(b []byte) error {
	v, err := time.ParseDuration(string(b))
	if err != nil {
		return err
	}
	d.Duration = v
	return nil
}

// Defaults returns a Config with every default applied.
func Defaults() Config {
	return Config{
		DBPath:   "bridge.db",
		LogLevel: "info",
		Options: Options{
			StandinRoles:       true,
			StandinRoleFormat:  "%s (slack)",
			BridgeOtherBots:    true,
			DiscordReplyMode:   "quote",
			SlackBroadcastMode: "thread",
			AddThreadMembers:   true,
			Catchup:            true,
			CatchupMaxAge:      Duration{24 * time.Hour},
			CatchupMaxMessages: 200,
		},
	}
}

// Load reads the TOML file at path over the defaults, then reads secrets from
// the environment. It does not validate; call Validate.
func Load(path string) (Config, error) {
	cfg := Defaults()
	md, err := toml.DecodeFile(path, &cfg)
	if err != nil {
		return cfg, fmt.Errorf("reading %s: %w", path, err)
	}
	if undec := md.Undecoded(); len(undec) > 0 {
		keys := make([]string, len(undec))
		for i, k := range undec {
			keys[i] = k.String()
		}
		return cfg, fmt.Errorf("%s: unknown keys: %s", path, strings.Join(keys, ", "))
	}
	if cfg.Options.NameSuffix != "" {
		if cfg.Options.SlackNameSuffix == "" {
			cfg.Options.SlackNameSuffix = cfg.Options.NameSuffix
		}
		if cfg.Options.DiscordNameSuffix == "" {
			cfg.Options.DiscordNameSuffix = cfg.Options.NameSuffix
		}
	}
	cfg.Secrets = SecretsFromEnv()
	return cfg, nil
}

// SecretsFromEnv reads the three tokens.
func SecretsFromEnv() Secrets {
	return Secrets{
		SlackBotToken:   strings.TrimSpace(os.Getenv("SLACK_BOT_TOKEN")),
		SlackAppToken:   strings.TrimSpace(os.Getenv("SLACK_APP_TOKEN")),
		DiscordBotToken: strings.TrimSpace(os.Getenv("DISCORD_BOT_TOKEN")),
	}
}

// Validate reports every problem in the config at once.
func (c Config) Validate() error {
	var errs []error
	add := func(format string, args ...any) { errs = append(errs, fmt.Errorf(format, args...)) }

	if c.DBPath == "" {
		add("db_path is required")
	}
	if len(c.Pairs) == 0 {
		add("at least one [[pair]] is required")
	}
	seen := map[string]bool{}
	guild := ""
	for i, p := range c.Pairs {
		label := p.Name
		if label == "" {
			label = fmt.Sprintf("#%d", i+1)
			add("pair %s: name is required", label)
		}
		if seen["name:"+p.Name] {
			add("pair %s: duplicate name", label)
		}
		seen["name:"+p.Name] = true
		if !looksLikeSlackChannel(p.SlackChannel) {
			add("pair %s: slack_channel %q is not a Slack channel ID (like C0123456789)", label, p.SlackChannel)
		}
		if !isSnowflake(p.DiscordGuild) {
			add("pair %s: discord_guild %q is not a Discord ID", label, p.DiscordGuild)
		}
		if !isSnowflake(p.DiscordChannel) {
			add("pair %s: discord_channel %q is not a Discord ID", label, p.DiscordChannel)
		}
		if seen["s:"+p.SlackChannel] || seen["d:"+p.DiscordChannel] {
			add("pair %s: a channel is already used by another pair", label)
		}
		seen["s:"+p.SlackChannel], seen["d:"+p.DiscordChannel] = true, true
		if guild != "" && p.DiscordGuild != guild {
			add("pair %s: every pair must use the same Discord server", label)
		}
		guild = p.DiscordGuild
	}
	o := c.Options
	if o.DiscordReplyMode != "quote" && o.DiscordReplyMode != "thread" {
		add("options.discord_reply_mode must be \"quote\" or \"thread\"")
	}
	if o.SlackBroadcastMode != "thread" && o.SlackBroadcastMode != "thread_and_channel" {
		add("options.slack_broadcast_mode must be \"thread\" or \"thread_and_channel\"")
	}
	if o.StandinRoles && strings.Count(o.StandinRoleFormat, "%s") != 1 {
		add("options.standin_role_format must contain exactly one %%s")
	}
	if o.CatchupMaxMessages < 0 || o.CatchupMaxAge.Duration < 0 {
		add("options.catchup limits must not be negative")
	}
	if c.Secrets.SlackBotToken == "" {
		add("SLACK_BOT_TOKEN is not set")
	} else if !strings.HasPrefix(c.Secrets.SlackBotToken, "xoxb-") {
		add("SLACK_BOT_TOKEN should be a bot token starting with xoxb-")
	}
	if c.Secrets.SlackAppToken == "" {
		add("SLACK_APP_TOKEN is not set")
	} else if !strings.HasPrefix(c.Secrets.SlackAppToken, "xapp-") {
		add("SLACK_APP_TOKEN should be an app-level token starting with xapp-")
	}
	if c.Secrets.DiscordBotToken == "" {
		add("DISCORD_BOT_TOKEN is not set")
	}
	return errors.Join(errs...)
}

// GuildID returns the one Discord server all pairs live in.
func (c Config) GuildID() string {
	if len(c.Pairs) == 0 {
		return ""
	}
	return c.Pairs[0].DiscordGuild
}

func looksLikeSlackChannel(s string) bool {
	if len(s) < 9 || (s[0] != 'C' && s[0] != 'G') {
		return false
	}
	for _, r := range s {
		if !(r >= 'A' && r <= 'Z' || r >= '0' && r <= '9') {
			return false
		}
	}
	return true
}

func isSnowflake(s string) bool {
	if len(s) < 15 || len(s) > 21 {
		return false
	}
	for _, r := range s {
		if r < '0' || r > '9' {
			return false
		}
	}
	return true
}
