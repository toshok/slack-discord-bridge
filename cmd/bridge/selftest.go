package main

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"log/slog"
	"net/url"
	"os"
	"strings"
	"time"

	"github.com/bwmarrin/discordgo"

	"bridge/internal/config"
)

// selftest drives a running bridge from outside, posting as identities that
// are not the bridge's own so the bridge treats them like real users:
//   - on Slack, with SELFTEST_SLACK_TOKEN (a user token, or another app's
//     bot token, with chat:write, reactions:write, channels:history);
//   - on Discord, through a temporary webhook it creates in the channel,
//     which the bridge sees as another integration (bridge_other_bots must
//     be true).
func selftest(cfg config.Config, log *slog.Logger) int {
	tester := os.Getenv("SELFTEST_SLACK_TOKEN")
	if tester == "" {
		fmt.Println("SELFTEST_SLACK_TOKEN is not set. It must be a Slack token that is not the bridge's own")
		fmt.Println("(for example a user token with chat:write, reactions:write and channels:history), so the")
		fmt.Println("bridge treats its posts as a person's. See TESTING.md.")
		return 2
	}
	if !cfg.Options.BridgeOtherBots {
		fmt.Println("selftest posts on Discord through a webhook, which needs bridge_other_bots = true.")
		return 2
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	p := cfg.Pairs[0]
	st := &selfTest{cfg: cfg, pair: p, tester: tester, ctx: ctx}
	if err := st.setup(); err != nil {
		fmt.Println("setup failed:", err)
		return 1
	}
	defer st.cleanup()
	st.runAll()
	if st.failed {
		return 1
	}
	return 0
}

type selfTest struct {
	cfg    config.Config
	pair   config.Pair
	tester string
	ctx    context.Context
	dg     *discordgo.Session
	hook   *discordgo.Webhook
	nonce  string
	failed bool

	slackRoot, discordRootCopy string // posted on Slack; its Discord copy
	discordMsg, slackCopy      string // posted on Discord; its Slack copy
	slackReply, discordReply   string
	cleanupSlack               []string
	cleanupDiscord             [][2]string // thread, id
}

const wait = 20 * time.Second

func (t *selfTest) setup() error {
	b := make([]byte, 4)
	rand.Read(b)
	t.nonce = "selftest-" + hex.EncodeToString(b)
	dg, err := discordgo.New("Bot " + t.cfg.Secrets.DiscordBotToken)
	if err != nil {
		return err
	}
	t.dg = dg
	t.hook, err = dg.WebhookCreate(t.pair.DiscordChannel, "bridge selftest", "", discordgo.WithContext(t.ctx))
	if err != nil {
		return fmt.Errorf("creating test webhook: %w", err)
	}
	return nil
}

func (t *selfTest) cleanup() {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	for _, ts := range t.cleanupSlack {
		slackCall(ctx, t.tester, "chat.delete", url.Values{"channel": {t.pair.SlackChannel}, "ts": {ts}}, nil)
	}
	for _, m := range t.cleanupDiscord {
		opts := []discordgo.RequestOption{discordgo.WithContext(ctx)}
		if m[0] != "" {
			opts = append(opts, threadOpt(m[0]))
		}
		t.dg.WebhookMessageDelete(t.hook.ID, t.hook.Token, m[1], opts...)
	}
	if t.hook != nil {
		t.dg.WebhookDelete(t.hook.ID, discordgo.WithContext(ctx))
	}
}

func threadOpt(id string) discordgo.RequestOption {
	return func(cfg *discordgo.RequestConfig) {
		q := cfg.Request.URL.Query()
		q.Set("thread_id", id)
		cfg.Request.URL.RawQuery = q.Encode()
	}
}

func (t *selfTest) step(name string, f func() error) {
	start := time.Now()
	if err := f(); err != nil {
		t.failed = true
		fmt.Printf("FAIL  %-44s %v\n", name, err)
		return
	}
	fmt.Printf("pass  %-44s %s\n", name, time.Since(start).Round(100*time.Millisecond))
}

// poll retries f until it reports done or the wait runs out.
func poll(ctx context.Context, f func() (bool, error)) error {
	deadline := time.Now().Add(wait)
	var last error
	for time.Now().Before(deadline) {
		done, err := f()
		if done {
			return nil
		}
		last = err
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(700 * time.Millisecond):
		}
	}
	if last != nil {
		return fmt.Errorf("timed out after %s: %v", wait, last)
	}
	return fmt.Errorf("timed out after %s", wait)
}

type slackMsg struct {
	TS        string `json:"ts"`
	Text      string `json:"text"`
	Username  string `json:"username"`
	ThreadTS  string `json:"thread_ts"`
	Reactions []struct {
		Name string `json:"name"`
	} `json:"reactions"`
}

func (t *selfTest) slackHistory(method string, form url.Values) ([]slackMsg, error) {
	var resp struct {
		Messages []slackMsg `json:"messages"`
	}
	form.Set("channel", t.pair.SlackChannel)
	form.Set("limit", "50")
	_, err := slackCall(t.ctx, t.cfg.Secrets.SlackBotToken, method, form, &resp)
	return resp.Messages, err
}

func (t *selfTest) findSlack(method string, form url.Values, match func(slackMsg) bool) (slackMsg, error) {
	var found slackMsg
	err := poll(t.ctx, func() (bool, error) {
		msgs, err := t.slackHistory(method, form)
		for _, m := range msgs {
			if match(m) {
				found = m
				return true, nil
			}
		}
		return false, err
	})
	return found, err
}

func (t *selfTest) findDiscord(channelID string, match func(*discordgo.Message) bool) (*discordgo.Message, error) {
	var found *discordgo.Message
	err := poll(t.ctx, func() (bool, error) {
		msgs, err := t.dg.ChannelMessages(channelID, 50, "", "", "", discordgo.WithContext(t.ctx))
		for _, m := range msgs {
			if match(m) {
				found = m
				return true, nil
			}
		}
		return false, err
	})
	return found, err
}

func (t *selfTest) slackPost(text, threadTS string) (string, error) {
	var resp struct {
		TS string `json:"ts"`
	}
	form := url.Values{"channel": {t.pair.SlackChannel}, "text": {text}}
	if threadTS != "" {
		form.Set("thread_ts", threadTS)
	}
	_, err := slackCall(t.ctx, t.tester, "chat.postMessage", form, &resp)
	if err == nil {
		t.cleanupSlack = append(t.cleanupSlack, resp.TS)
	}
	return resp.TS, err
}

func (t *selfTest) discordPost(text, threadID string) (string, error) {
	m, err := t.dg.WebhookThreadExecute(t.hook.ID, t.hook.Token, true, threadID,
		&discordgo.WebhookParams{Content: text, Username: "selftest"}, discordgo.WithContext(t.ctx))
	if err != nil {
		return "", err
	}
	t.cleanupDiscord = append(t.cleanupDiscord, [2]string{threadID, m.ID})
	return m.ID, nil
}

func (t *selfTest) runAll() {
	n := t.nonce
	t.step("Slack -> Discord message", func() error {
		ts, err := t.slackPost(n+" from slack", "")
		if err != nil {
			return err
		}
		t.slackRoot = ts
		m, err := t.findDiscord(t.pair.DiscordChannel, func(m *discordgo.Message) bool { return strings.Contains(m.Content, n+" from slack") })
		if err == nil {
			t.discordRootCopy = m.ID
			if m.WebhookID == "" {
				return fmt.Errorf("arrived, but not through the bridge's webhook")
			}
		}
		return err
	})
	t.step("Discord -> Slack message", func() error {
		id, err := t.discordPost(n+" from discord", "")
		if err != nil {
			return err
		}
		t.discordMsg = id
		m, err := t.findSlack("conversations.history", url.Values{}, func(m slackMsg) bool { return strings.Contains(m.Text, n+" from discord") })
		t.slackCopy = m.TS
		if err == nil && m.Username != "selftest" {
			return fmt.Errorf("arrived as %q, not under the sender's name", m.Username)
		}
		return err
	})
	t.step("Slack thread reply -> Discord thread", func() error {
		if t.slackRoot == "" || t.discordRootCopy == "" {
			return fmt.Errorf("skipped: first step failed")
		}
		ts, err := t.slackPost(n+" slack reply", t.slackRoot)
		if err != nil {
			return err
		}
		t.slackReply = ts
		// The Discord thread's ID is the root copy's ID.
		_, err = t.findDiscord(t.discordRootCopy, func(m *discordgo.Message) bool { return strings.Contains(m.Content, n+" slack reply") })
		return err
	})
	t.step("Discord thread reply -> Slack thread", func() error {
		if t.slackRoot == "" || t.discordRootCopy == "" {
			return fmt.Errorf("skipped: first step failed")
		}
		id, err := t.discordPost(n+" discord reply", t.discordRootCopy)
		if err != nil {
			return err
		}
		t.discordReply = id
		_, err = t.findSlack("conversations.replies", url.Values{"ts": {t.slackRoot}}, func(m slackMsg) bool {
			return strings.Contains(m.Text, n+" discord reply")
		})
		return err
	})
	t.step("Slack edit -> Discord", func() error {
		if t.slackRoot == "" {
			return fmt.Errorf("skipped")
		}
		if _, err := slackCall(t.ctx, t.tester, "chat.update", url.Values{"channel": {t.pair.SlackChannel}, "ts": {t.slackRoot}, "text": {n + " edited on slack"}}, nil); err != nil {
			return err
		}
		_, err := t.findDiscord(t.pair.DiscordChannel, func(m *discordgo.Message) bool { return strings.Contains(m.Content, n+" edited on slack") })
		return err
	})
	t.step("Discord edit -> Slack", func() error {
		if t.discordMsg == "" {
			return fmt.Errorf("skipped")
		}
		text := n + " edited on discord"
		if _, err := t.dg.WebhookMessageEdit(t.hook.ID, t.hook.Token, t.discordMsg, &discordgo.WebhookEdit{Content: &text}, discordgo.WithContext(t.ctx)); err != nil {
			return err
		}
		_, err := t.findSlack("conversations.history", url.Values{}, func(m slackMsg) bool { return strings.Contains(m.Text, text) })
		return err
	})
	t.step("Slack reaction -> Discord", func() error {
		if t.slackRoot == "" || t.discordRootCopy == "" {
			return fmt.Errorf("skipped")
		}
		if _, err := slackCall(t.ctx, t.tester, "reactions.add", url.Values{"channel": {t.pair.SlackChannel}, "timestamp": {t.slackRoot}, "name": {"white_check_mark"}}, nil); err != nil {
			return err
		}
		return poll(t.ctx, func() (bool, error) {
			m, err := t.dg.ChannelMessage(t.pair.DiscordChannel, t.discordRootCopy, discordgo.WithContext(t.ctx))
			if err != nil {
				return false, err
			}
			for _, r := range m.Reactions {
				if r.Emoji.Name == "✅" {
					return true, nil
				}
			}
			return false, nil
		})
	})
	t.step("Slack reaction removed -> Discord", func() error {
		if t.slackRoot == "" || t.discordRootCopy == "" {
			return fmt.Errorf("skipped")
		}
		if _, err := slackCall(t.ctx, t.tester, "reactions.remove", url.Values{"channel": {t.pair.SlackChannel}, "timestamp": {t.slackRoot}, "name": {"white_check_mark"}}, nil); err != nil {
			return err
		}
		return poll(t.ctx, func() (bool, error) {
			m, err := t.dg.ChannelMessage(t.pair.DiscordChannel, t.discordRootCopy, discordgo.WithContext(t.ctx))
			if err != nil {
				return false, err
			}
			for _, r := range m.Reactions {
				if r.Emoji.Name == "✅" {
					return false, nil
				}
			}
			return true, nil
		})
	})
	t.step("Slack delete -> Discord", func() error {
		if t.slackReply == "" || t.discordRootCopy == "" {
			return fmt.Errorf("skipped")
		}
		if _, err := slackCall(t.ctx, t.tester, "chat.delete", url.Values{"channel": {t.pair.SlackChannel}, "ts": {t.slackReply}}, nil); err != nil {
			return err
		}
		return poll(t.ctx, func() (bool, error) {
			msgs, err := t.dg.ChannelMessages(t.discordRootCopy, 50, "", "", "", discordgo.WithContext(t.ctx))
			if err != nil {
				return false, err
			}
			for _, m := range msgs {
				if strings.Contains(m.Content, n+" slack reply") {
					return false, nil
				}
			}
			return true, nil
		})
	})
	t.step("Discord delete -> Slack", func() error {
		if t.discordMsg == "" || t.slackCopy == "" {
			return fmt.Errorf("skipped")
		}
		if err := t.dg.WebhookMessageDelete(t.hook.ID, t.hook.Token, t.discordMsg, discordgo.WithContext(t.ctx)); err != nil {
			return err
		}
		return poll(t.ctx, func() (bool, error) {
			msgs, err := t.slackHistory("conversations.history", url.Values{})
			if err != nil {
				return false, err
			}
			for _, m := range msgs {
				if m.TS == t.slackCopy && !strings.Contains(m.Text, "This message was deleted") {
					return false, nil
				}
			}
			return true, nil
		})
	})
}
