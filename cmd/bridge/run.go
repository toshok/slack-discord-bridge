package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"os/signal"
	"sort"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/slack-go/slack"

	"bridge/internal/config"
	"bridge/internal/discordside"
	"bridge/internal/event"
	"bridge/internal/identity"
	"bridge/internal/router"
	"bridge/internal/slackside"
	"bridge/internal/store"
)

func run(cfg config.Config, log *slog.Logger) int {
	if err := runBridge(cfg, log); err != nil {
		log.Error("bridge stopped", "err", err)
		return 1
	}
	return 0
}

func runBridge(cfg config.Config, log *slog.Logger) error {
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	st, err := store.Open(ctx, cfg.DBPath)
	if err != nil {
		return fmt.Errorf("opening %s: %w", cfg.DBPath, err)
	}
	defer st.Close()

	sc := slackside.New(cfg.Secrets.SlackBotToken, cfg.Secrets.SlackAppToken, "", log)
	dir := identity.New(cfg, st, sc, nil, nil, log)
	if err := dir.Load(ctx); err != nil {
		return err
	}
	if err := sc.Init(ctx, dir.SlackUser, cfg.Options.BridgeOtherBots); err != nil {
		return err
	}

	dc, err := discordside.New(cfg.Secrets.DiscordBotToken, cfg.GuildID(), log)
	if err != nil {
		return err
	}
	dc.BridgeOtherBots = cfg.Options.BridgeOtherBots

	// Workers get their own context so a shutdown can drain the queue
	// with working API calls after ingestion stops.
	workCtx, cancelWork := context.WithCancel(context.Background())
	defer cancelWork()
	var workers []*router.Worker
	for _, p := range cfg.Pairs {
		workers = append(workers, &router.Worker{
			Pair: p, Opts: cfg.Options, Store: st,
			Slack: sc, Discord: discordside.Sink{C: dc, ChannelID: p.DiscordChannel},
			Resolver: identity.Resolver{Dir: dir, Pair: p}, Log: log,
		})
	}
	rt := router.New(log, workers...)
	g := &gate{rt: rt}

	// After a connection drop that lost events (a Discord session that could
	// not resume, or a Slack outage longer than its retries), replay what
	// that side posted in the gap. Anything already bridged is skipped.
	dc.Reconnected = func(lost time.Time) {
		for _, p := range cfg.Pairs {
			replayGap(ctx, cfg, sc, dc, p, event.Discord, lost, g.Dispatch, log)
		}
	}

	dc.Run(ctx, discordside.Handlers{
		Dispatch: g.Dispatch,
		Allowed:  func(ch string) bool { return rt.Allowed(event.Discord, ch) },
		Link:     linkReply(dir),
	})
	if err := dc.Open(ctx); err != nil {
		return err
	}
	defer dc.Close()
	for _, p := range cfg.Pairs {
		if _, err := dc.EnsureWebhook(ctx, p.DiscordChannel); err != nil {
			return fmt.Errorf("pair %s: %w", p.Name, err)
		}
	}
	if err := dc.RegisterCommands(ctx); err != nil {
		log.Warn("could not register /link", "err", err)
	}
	dir.SetDiscord(dc, dc)

	rt.Start(workCtx)
	go dir.RunSync(ctx)

	health := startHealth(cfg.HealthAddr, sc, dc, log)
	defer health()

	slackDone := make(chan error, 1)
	go func() {
		slackDone <- sc.Run(ctx, slackside.Handlers{
			Dispatch:       g.Dispatch,
			Allowed:        func(ch string) bool { return rt.Allowed(event.Slack, ch) },
			MembersChanged: func(string) { dir.RequestSync() },
			UserChanged:    dir.SlackUserChanged,
			SlashCommand:   slashCommand(dir),
			FileShared: func(fileID, ts string) {
				if ok, err := st.SetFileShareTS(ctx, fileID, ts); err != nil {
					log.Warn("recording file share", "err", err)
				} else if ok {
					log.Info("file share ts recorded late", "file", fileID, "ts", ts)
				}
			},
			Reconnected: func(lost time.Time) {
				for _, p := range cfg.Pairs {
					replayGap(ctx, cfg, sc, dc, p, event.Slack, lost, g.Dispatch, log)
				}
			},
		})
	}()

	// Replay what was missed while down, then let live events through.
	for _, w := range workers {
		for _, ev := range catchUp(ctx, cfg, st, sc, dc, w.Pair, log) {
			w.Enqueue(ev)
		}
	}
	g.Open()
	log.Info("bridge running", "pairs", len(cfg.Pairs), "version", version)

	var exitErr error
	select {
	case <-ctx.Done():
		log.Info("shutting down: draining queue")
	case err := <-slackDone:
		// Socket Mode reconnects by itself; it only gives up for good
		// reasons (bad token). Exit non-zero so a supervisor notices.
		if err == nil {
			err = errors.New("slack connection ended")
		}
		log.Error("slack connection ended; shutting down", "err", err)
		exitErr = err
	}
	g.Close()
	dc.Close()
	stop()
	drained := make(chan struct{})
	go func() { rt.Stop(); close(drained) }()
	select {
	case <-drained:
	case <-time.After(30 * time.Second):
		log.Warn("queue not drained within 30s; stopping anyway")
		cancelWork()
	}
	return exitErr
}

// gate holds live events until catch-up has been queued, so replayed
// history goes first, and drops events once shutdown begins.
//
// Once open, dispatchers share a read lock, so one source waiting on a full
// queue does not hold up another. Close takes the write lock, so no
// dispatch is in flight when the queues are closed.
type gate struct {
	mu     sync.RWMutex
	rt     *router.Router
	open   bool
	closed bool
	buf    []event.Event
}

func (g *gate) Dispatch(ev event.Event) {
	g.mu.RLock()
	if g.open && !g.closed {
		g.rt.Dispatch(ev)
		g.mu.RUnlock()
		return
	}
	g.mu.RUnlock()
	g.mu.Lock()
	defer g.mu.Unlock()
	switch {
	case g.closed:
	case !g.open:
		g.buf = append(g.buf, ev)
	default:
		g.rt.Dispatch(ev)
	}
}

func (g *gate) Open() {
	g.mu.Lock()
	defer g.mu.Unlock()
	for _, ev := range g.buf {
		g.rt.Dispatch(ev)
	}
	g.buf, g.open = nil, true
}

func (g *gate) Close() {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.closed = true
}

// catchUp fetches what each side missed since the stored cursors. On the
// very first run it only records "now", so history is never imported.
func catchUp(ctx context.Context, cfg config.Config, st *store.Store, sc *slackside.Client, dc *discordside.Client, p config.Pair, log *slog.Logger) []event.Event {
	cur, ok, err := st.Cursor(ctx, p.Name)
	if err != nil {
		log.Error("reading cursor", "err", err)
		return nil
	}
	if !ok || cur.SlackTS == "" || cur.DiscordMessageID == "" {
		now := time.Now()
		if cur.SlackTS == "" {
			st.AdvanceSlackCursor(ctx, p.Name, fmt.Sprintf("%d.000000", now.Unix()))
		}
		if cur.DiscordMessageID == "" {
			st.AdvanceDiscordCursor(ctx, p.Name, discordside.SnowflakeAt(now))
		}
		return nil
	}
	if !cfg.Options.Catchup {
		return nil
	}
	o := cfg.Options
	var out []event.Event
	sEvs, sCut, err := sc.CatchUp(ctx, p.SlackChannel, cur.SlackTS, o.CatchupMaxAge.Duration, o.CatchupMaxMessages)
	if err != nil {
		log.Error("slack catch-up failed", "pair", p.Name, "err", err)
	}
	dEvs, dCut, err := dc.CatchUp(ctx, p.DiscordChannel, cur.DiscordMessageID, o.CatchupMaxAge.Duration, o.CatchupMaxMessages)
	if err != nil {
		log.Error("discord catch-up failed", "pair", p.Name, "err", err)
	}
	if sCut || dCut {
		log.Warn("catch-up cut short by its limits", "pair", p.Name, "slack_truncated", sCut, "discord_truncated", dCut,
			"max_age", o.CatchupMaxAge.Duration, "max_messages", o.CatchupMaxMessages)
	}
	out = append(append(out, sEvs...), dEvs...)
	// Interleave both sides by time so conversations replay in order.
	sort.SliceStable(out, func(i, j int) bool { return out[i].Time.Before(out[j].Time) })
	log.Info("catch-up", "pair", p.Name, "slack", len(sEvs), "discord", len(dEvs))
	return out
}

// replayGap fetches what one side posted after a connection drop and
// dispatches it. It starts a little before the drop, as the last events
// before it may not have been delivered either.
func replayGap(ctx context.Context, cfg config.Config, sc *slackside.Client, dc *discordside.Client, p config.Pair,
	side event.Platform, lost time.Time, dispatch func(event.Event), log *slog.Logger) {
	if !cfg.Options.Catchup {
		return
	}
	since := lost.Add(-2 * time.Minute)
	o := cfg.Options
	var evs []event.Event
	var cut bool
	var err error
	if side == event.Slack {
		evs, cut, err = sc.CatchUp(ctx, p.SlackChannel, fmt.Sprintf("%d.000000", since.Unix()), o.CatchupMaxAge.Duration, o.CatchupMaxMessages)
	} else {
		evs, cut, err = dc.CatchUp(ctx, p.DiscordChannel, discordside.SnowflakeAt(since), o.CatchupMaxAge.Duration, o.CatchupMaxMessages)
	}
	if err != nil {
		log.Error("reconnect catch-up failed", "pair", p.Name, "side", side, "err", err)
		return
	}
	if cut {
		log.Warn("reconnect catch-up cut short by its limits", "pair", p.Name, "side", side)
	}
	log.Info("reconnect catch-up", "pair", p.Name, "side", side, "since", since, "messages", len(evs))
	for _, ev := range evs {
		dispatch(ev)
	}
}

func slashCommand(dir *identity.Directory) func(context.Context, slack.SlashCommand) string {
	return func(ctx context.Context, cmd slack.SlashCommand) string {
		if cmd.Command != "/bridge-link" {
			return ""
		}
		switch strings.ToLower(strings.TrimSpace(cmd.Text)) {
		case "remove", "unlink":
			ok, err := dir.Unlink(ctx, cmd.UserID)
			switch {
			case err != nil:
				return "Something went wrong unlinking your account. Please try again."
			case !ok:
				return "Your Slack account isn't linked to a Discord account."
			}
			return "Done. Your Slack account is no longer linked to a Discord account."
		case "", "start":
			code, err := dir.StartLink(ctx, cmd.UserID)
			if err != nil {
				return "Something went wrong creating a link code. Please try again."
			}
			return fmt.Sprintf("Your link code is *%s*. In Discord, run `/link code:%s` within %d minutes.\n"+
				"Linking means mentions of you reach you on whichever side they're written. Run `/bridge-link remove` to undo it.",
				code, code, int(identity.LinkCodeTTL.Minutes()))
		}
		return "Usage: `/bridge-link` to get a code, or `/bridge-link remove` to unlink."
	}
}

func linkReply(dir *identity.Directory) func(context.Context, string, string) string {
	return func(ctx context.Context, code, discordID string) string {
		name, err := dir.CompleteLink(ctx, code, discordID)
		if errors.Is(err, store.ErrCodeInvalid) {
			return "That code is invalid or has expired. Run `/bridge-link` in Slack to get a new one."
		}
		if err != nil {
			return "Something went wrong linking your account. Please try again."
		}
		return fmt.Sprintf("Linked to Slack user **%s**. Mentions of you on either side now reach you here.", name)
	}
}

// startHealth serves /healthz on addr, if set, and returns a stop function.
func startHealth(addr string, sc *slackside.Client, dc *discordside.Client, log *slog.Logger) func() {
	if addr == "" {
		return func() {}
	}
	mux := http.NewServeMux()
	mux.HandleFunc("/healthz", func(w http.ResponseWriter, r *http.Request) {
		state := map[string]bool{"slack": sc.Connected(), "discord": dc.Connected()}
		w.Header().Set("Content-Type", "application/json")
		if !state["slack"] || !state["discord"] {
			w.WriteHeader(http.StatusServiceUnavailable)
		}
		json.NewEncoder(w).Encode(state)
	})
	srv := &http.Server{Addr: addr, Handler: mux, ReadHeaderTimeout: 5 * time.Second}
	go func() {
		if err := srv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			log.Error("health endpoint", "err", err)
		}
	}()
	return func() {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		srv.Shutdown(ctx)
	}
}
