package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

const sample = `
db_path = "/data/bridge.db"
health_addr = "127.0.0.1:8080"

[[pair]]
name = "main"
slack_channel = "C0123456789"
discord_guild = "123456789012345678"
discord_channel = "234567890123456789"

[options]
name_suffix = " (bridged)"
catchup_max_age = "2h"
`

func writeConfig(t *testing.T, body string) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "bridge.toml")
	if err := os.WriteFile(p, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}

func setSecrets(t *testing.T) {
	t.Setenv("SLACK_BOT_TOKEN", "xoxb-1")
	t.Setenv("SLACK_APP_TOKEN", "xapp-1")
	t.Setenv("DISCORD_BOT_TOKEN", "abc")
}

func TestLoadAppliesDefaultsAndOverrides(t *testing.T) {
	setSecrets(t)
	cfg, err := Load(writeConfig(t, sample))
	if err != nil {
		t.Fatal(err)
	}
	if err := cfg.Validate(); err != nil {
		t.Fatalf("validate: %v", err)
	}
	if cfg.Options.CatchupMaxAge.Duration != 2*time.Hour {
		t.Errorf("catchup_max_age = %v", cfg.Options.CatchupMaxAge)
	}
	if cfg.Options.CatchupMaxMessages != 200 || !cfg.Options.StandinRoles || cfg.Options.DiscordReplyMode != "quote" {
		t.Errorf("defaults not applied: %+v", cfg.Options)
	}
	if cfg.Options.SlackNameSuffix != " (bridged)" || cfg.Options.DiscordNameSuffix != " (bridged)" {
		t.Errorf("name_suffix not spread: %+v", cfg.Options)
	}
	if cfg.GuildID() != "123456789012345678" {
		t.Errorf("GuildID = %q", cfg.GuildID())
	}
}

func TestLoadRejectsUnknownKeys(t *testing.T) {
	setSecrets(t)
	_, err := Load(writeConfig(t, sample+"\nbogus = 1\n"))
	if err == nil || !strings.Contains(err.Error(), "bogus") {
		t.Fatalf("want unknown key error, got %v", err)
	}
}

func TestValidateReportsEverything(t *testing.T) {
	t.Setenv("SLACK_BOT_TOKEN", "")
	t.Setenv("SLACK_APP_TOKEN", "xoxb-wrong")
	t.Setenv("DISCORD_BOT_TOKEN", "")
	cfg, err := Load(writeConfig(t, `
[[pair]]
name = "a"
slack_channel = "general"
discord_guild = "1"
discord_channel = "234567890123456789"
[options]
discord_reply_mode = "inline"
`))
	if err != nil {
		t.Fatal(err)
	}
	err = cfg.Validate()
	if err == nil {
		t.Fatal("expected errors")
	}
	for _, want := range []string{"slack_channel", "discord_guild", "discord_reply_mode", "SLACK_BOT_TOKEN", "SLACK_APP_TOKEN", "DISCORD_BOT_TOKEN"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("missing %q in %v", want, err)
		}
	}
}
