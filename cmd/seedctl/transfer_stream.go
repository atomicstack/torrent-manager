package main

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"sync"
	"time"

	"github.com/atomicstack/torrent-manager/internal/api"
)

type transferState map[string]api.Transfer

// All viewers share one reader. A slow viewer needs only the latest immutable
// state: its stream computes changes relative to what it actually delivered.
type transferHub struct {
	mu      sync.Mutex
	viewers map[chan transferState]struct{}
	latest  transferState
	wake    chan struct{}
	cancel  context.CancelFunc
}

func (h *transferHub) notify() {
	h.mu.Lock()
	defer h.mu.Unlock()
	select {
	case h.wake <- struct{}{}:
	default:
	}
}

func (h *transferHub) subscribe(c rtorrentClient) (<-chan transferState, func()) {
	h.mu.Lock()
	defer h.mu.Unlock()
	ch := make(chan transferState, 1)
	if len(h.viewers) == 0 {
		ctx, cancel := context.WithCancel(context.Background())
		h.cancel = cancel
		h.wake = make(chan struct{}, 1)
		h.viewers = make(map[chan transferState]struct{})
		go h.run(ctx, c, h.wake)
	}
	h.viewers[ch] = struct{}{}
	if h.latest != nil {
		ch <- h.latest
	}
	return ch, func() {
		h.mu.Lock()
		defer h.mu.Unlock()
		delete(h.viewers, ch)
		if len(h.viewers) == 0 {
			h.cancel()
			h.latest = nil
			h.wake = nil
		}
	}
}

func (h *transferHub) run(ctx context.Context, c rtorrentClient, wake <-chan struct{}) {
	go watchTransferEvents(ctx, c, h.notify)
	// rTorrent has lifecycle hooks but no byte counter or rate change hook.
	ticker := time.NewTicker(3 * time.Second)
	defer ticker.Stop()
	for ctx.Err() == nil {
		rows, err := c.Transfers()
		var state transferState
		if err == nil {
			state = make(transferState, len(rows))
			for _, row := range rows {
				state[row.Hash] = row
			}
		}
		h.mu.Lock()
		if ctx.Err() != nil {
			h.mu.Unlock()
			return
		}
		h.latest = state
		for ch := range h.viewers {
			select {
			case <-ch:
			default:
			}
			ch <- state
		}
		h.mu.Unlock()
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		case <-wake:
			// Coalesce bursts and let rTorrent finish applying the change.
			select {
			case <-ctx.Done():
				return
			case <-time.After(100 * time.Millisecond):
			}
			select {
			case <-wake:
			default:
			}
		}
	}
}

type transferUpdate struct {
	Transfers []api.Transfer `json:"transfers"`
	Removed   []string       `json:"removed,omitempty"`
	Roots     *[]string      `json:"roots,omitempty"` // present only for the initial snapshot
}

func (h *handler) transferStream(w http.ResponseWriter, r *http.Request) {
	changes, unsubscribe := h.live.subscribe(h.c)
	defer unsubscribe()
	rc := http.NewResponseController(w)
	heartbeat := time.NewTicker(10 * time.Second)
	defer heartbeat.Stop()
	var last transferState
	for {
		var payload []byte
		select {
		case <-r.Context().Done():
			return
		case <-heartbeat.C:
			if last == nil {
				continue
			}
			payload = []byte(": keepalive\n\n")
		case current := <-changes:
			if current == nil {
				if last == nil {
					http.Error(w, "could not read transfers", 502)
				}
				return
			}
			update := transferUpdate{Transfers: []api.Transfer{}}
			if last == nil {
				roots := h.rootNames()
				update.Roots = &roots
				w.Header().Set("Content-Type", "text/event-stream")
				w.Header().Set("Cache-Control", "no-store")
				w.Header().Set("X-Accel-Buffering", "no")
			}
			for hash, row := range current {
				if old, ok := last[hash]; !ok || old != row {
					update.Transfers = append(update.Transfers, row)
				}
			}
			for hash := range last {
				if _, ok := current[hash]; !ok {
					update.Removed = append(update.Removed, hash)
				}
			}
			if last != nil && len(update.Transfers)+len(update.Removed) == 0 {
				continue
			}
			data, err := json.Marshal(update)
			if err != nil {
				return
			}
			payload = fmt.Appendf(nil, "data: %s\n\n", data)
			if last == nil {
				slog.Info("transfer stream opened", "phone", isPhone(r), "rows", len(current))
			}
			last = current
		}
		_ = rc.SetWriteDeadline(time.Now().Add(20 * time.Second))
		if _, err := w.Write(payload); err != nil || rc.Flush() != nil {
			return
		}
		_ = rc.SetWriteDeadline(time.Time{})
	}
}
