package ami

import (
	"bufio"
	"context"
	"fmt"
	"log"
	"net"
	"strings"
	"sync"
	"time"
)

var confEvents = map[string]struct{}{
	"ConfbridgeJoin":   {},
	"ConfbridgeLeave":  {},
	"ConfbridgeMute":   {},
	"ConfbridgeUnmute": {},
	"ConfbridgeStart":  {},
	"ConfbridgeEnd":    {},
}

var watcherBackoff = []time.Duration{
	1 * time.Second,
	2 * time.Second,
	5 * time.Second,
	10 * time.Second,
	30 * time.Second,
}

// EventWatcher maintains a persistent AMI TCP connection, subscribes to
// ConfBridge events, sends periodic Ping keepalives, reconnects with backoff,
// and triggers onChange (debounced and serialized) on membership/mute changes.
type EventWatcher struct {
	cfg        Config
	conference string
	onChange   func(context.Context)
	debounce   time.Duration

	mu          sync.Mutex
	debounceTmr *time.Timer
	syncRunning bool
	resyncAgain bool
}

func NewEventWatcher(cfg Config, conference string, onChange func(context.Context)) *EventWatcher {
	return &EventWatcher{
		cfg:        cfg,
		conference: conference,
		onChange:   onChange,
		debounce:   150 * time.Millisecond,
	}
}

// Run blocks until ctx is canceled. Launch in its own goroutine.
func (w *EventWatcher) Run(ctx context.Context) {
	if !w.cfg.IsConfigured() {
		return
	}
	attempt := 0
	for ctx.Err() == nil {
		resetBackoff, err := w.runOnce(ctx)
		if resetBackoff {
			attempt = 0
		}
		if err != nil && ctx.Err() == nil {
			log.Printf("[AMI Watcher] connection error: %v", err)
		}
		if ctx.Err() != nil {
			return
		}
		idx := attempt
		if idx >= len(watcherBackoff) {
			idx = len(watcherBackoff) - 1
		}
		attempt++
		select {
		case <-ctx.Done():
			return
		case <-time.After(watcherBackoff[idx]):
		}
	}
}

func (w *EventWatcher) scheduleSync(ctx context.Context, immediate bool) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if ctx.Err() != nil {
		return
	}
	if w.debounceTmr != nil {
		w.debounceTmr.Stop()
		w.debounceTmr = nil
	}
	if immediate {
		go w.runSync(ctx)
		return
	}
	w.debounceTmr = time.AfterFunc(w.debounce, func() {
		w.runSync(ctx)
	})
}

func (w *EventWatcher) runSync(ctx context.Context) {
	w.mu.Lock()
	if w.syncRunning {
		w.resyncAgain = true
		w.mu.Unlock()
		return
	}
	w.syncRunning = true
	w.mu.Unlock()

	for {
		w.onChange(ctx)

		w.mu.Lock()
		if !w.resyncAgain || ctx.Err() != nil {
			w.syncRunning = false
			w.resyncAgain = false
			w.mu.Unlock()
			return
		}
		w.resyncAgain = false
		w.mu.Unlock()
	}
}

func (w *EventWatcher) runOnce(ctx context.Context) (bool, error) {
	dialer := &net.Dialer{Timeout: 6 * time.Second}
	conn, err := dialer.DialContext(ctx, "tcp", w.cfg.Address())
	if err != nil {
		return false, err
	}
	if tcp, ok := conn.(*net.TCPConn); ok {
		_ = tcp.SetNoDelay(true)
	}
	defer conn.Close()

	// Cancel-aware closer + periodic Ping keepalive.
	pingDone := make(chan struct{})
	defer close(pingDone)
	go func() {
		ticker := time.NewTicker(30 * time.Second)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				_ = conn.Close()
				return
			case <-pingDone:
				return
			case <-ticker.C:
				_ = conn.SetWriteDeadline(time.Now().Add(4 * time.Second))
				if _, err := conn.Write([]byte("Action: Ping\r\n\r\n")); err != nil {
					_ = conn.Close()
					return
				}
			}
		}
	}()

	login := fmt.Sprintf("Action: Login\r\nUsername: %s\r\nSecret: %s\r\nEvents: on\r\n\r\n", w.cfg.Username, w.cfg.Secret)
	_ = conn.SetWriteDeadline(time.Now().Add(5 * time.Second))
	if _, err := conn.Write([]byte(login)); err != nil {
		return false, err
	}

	r := bufio.NewReader(conn)
	loggedIn := false
	var block strings.Builder

	for {
		_ = conn.SetReadDeadline(time.Now().Add(75 * time.Second))
		line, err := r.ReadString('\n')
		if err != nil {
			return loggedIn, err
		}
		trimmed := strings.TrimRight(line, "\r\n")
		if trimmed != "" {
			block.WriteString(trimmed)
			block.WriteByte('\n')
			continue
		}
		if block.Len() == 0 {
			continue
		}

		blk := block.String()
		block.Reset()

		if !loggedIn {
			if strings.Contains(blk, "Response: Success") {
				loggedIn = true
				w.scheduleSync(ctx, true)
			} else if strings.Contains(blk, "Response: Error") {
				return false, fmt.Errorf("AMI watcher login failed: %s", strings.TrimSpace(blk))
			}
			continue
		}

		w.handleBlock(ctx, blk)
	}
}

func (w *EventWatcher) handleBlock(ctx context.Context, block string) {
	var event, conf string
	for _, line := range strings.Split(block, "\n") {
		idx := strings.IndexByte(line, ':')
		if idx <= 0 {
			continue
		}
		k := strings.TrimSpace(line[:idx])
		v := strings.TrimSpace(line[idx+1:])
		if k == "Event" {
			event = v
		} else if k == "Conference" {
			conf = v
		}
	}
	if _, ok := confEvents[event]; !ok {
		return
	}
	if conf != "" && conf != w.conference {
		return
	}
	w.scheduleSync(ctx, false)
}
