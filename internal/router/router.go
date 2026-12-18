package router

import (
	"context"
	"log/slog"

	"bridge/internal/event"
)

// Router hands each event to the worker of the pair its channel belongs to.
// Events from any other channel are dropped: this is the code-level half of
// the one-channel-per-side guarantee.
type Router struct {
	bySlack   map[string]*Worker
	byDiscord map[string]*Worker
	workers   []*Worker
	log       *slog.Logger
}

// New builds a router over the given workers.
func New(log *slog.Logger, workers ...*Worker) *Router {
	r := &Router{bySlack: map[string]*Worker{}, byDiscord: map[string]*Worker{}, workers: workers, log: log}
	for _, w := range workers {
		r.bySlack[w.Pair.SlackChannel] = w
		r.byDiscord[w.Pair.DiscordChannel] = w
	}
	return r
}

// Start starts every worker.
func (r *Router) Start(ctx context.Context) {
	for _, w := range r.workers {
		w.Start(ctx)
	}
}

// Dispatch queues an event for its pair's worker.
func (r *Router) Dispatch(ev event.Event) {
	var w *Worker
	if ev.Source == event.Slack {
		w = r.bySlack[ev.SourceChannel]
	} else {
		w = r.byDiscord[ev.SourceChannel]
	}
	if w == nil {
		r.log.Debug("event from an unbridged channel dropped", "source", ev.Source, "channel", ev.SourceChannel)
		return
	}
	w.Enqueue(ev)
}

// Allowed reports whether a channel is bridged on the given side.
func (r *Router) Allowed(p event.Platform, channel string) bool {
	if p == event.Slack {
		return r.bySlack[channel] != nil
	}
	return r.byDiscord[channel] != nil
}

// Workers returns the workers.
func (r *Router) Workers() []*Worker { return r.workers }

// Stop drains every worker's queue.
func (r *Router) Stop() {
	for _, w := range r.workers {
		w.Stop()
	}
}
