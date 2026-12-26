// Package health reports the program state to any service that accepts plain
// HTTP GET requests.
package health

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"time"
)

const (
	requestTimeout = 10 * time.Second
	closeTimeout   = 15 * time.Second
	attempts       = 3
)

// Reporter sends states in the background, so that a slow or broken health
// service never delays mail processing.
type Reporter struct {
	upURL, downURL string
	log            *slog.Logger
	minInterval    time.Duration
	retryDelay     time.Duration

	states chan bool
	ctx    context.Context
	cancel context.CancelFunc
	done   chan struct{}
}

// New starts a reporter. Empty URLs disable the matching request.
func New(upURL, downURL string, log *slog.Logger) *Reporter {
	return newReporter(upURL, downURL, log, 45*time.Second, 2*time.Second)
}

func newReporter(upURL, downURL string, log *slog.Logger, minInterval, retryDelay time.Duration) *Reporter {
	ctx, cancel := context.WithCancel(context.Background())
	r := &Reporter{
		upURL: upURL, downURL: downURL, log: log,
		minInterval: minInterval, retryDelay: retryDelay,
		states: make(chan bool, 1),
		ctx:    ctx, cancel: cancel, done: make(chan struct{}),
	}
	go r.run()
	return r
}

// Report queues a state without blocking. A newer state replaces a queued one.
// It must be called from a single goroutine, and not after Close.
func (r *Reporter) Report(up bool) {
	for {
		select {
		case r.states <- up:
			return
		default:
		}
		select {
		case <-r.states:
		default:
		}
	}
}

// Close sends the queued state, if any, and stops the reporter.
func (r *Reporter) Close() {
	close(r.states)
	select {
	case <-r.done:
	case <-time.After(closeTimeout):
	}
	r.cancel()
	<-r.done
}

func (r *Reporter) run() {
	defer close(r.done)
	var lastState bool
	var lastSent time.Time
	for up := range r.states {
		target := r.downURL
		if up {
			target = r.upURL
		}
		if target == "" || (up == lastState && !lastSent.IsZero() && time.Since(lastSent) < r.minInterval) {
			continue
		}
		if err := r.send(target); err != nil {
			r.log.Warn("health report failed", "up", up, "error", err)
			continue
		}
		lastState, lastSent = up, time.Now()
	}
}

func (r *Reporter) send(target string) error {
	var err error
	for i := range attempts {
		if i > 0 {
			select {
			case <-time.After(r.retryDelay):
			case <-r.ctx.Done():
				return r.ctx.Err()
			}
		}
		if err = r.get(target); err == nil {
			return nil
		}
	}
	return err
}

func (r *Reporter) get(target string) error {
	ctx, cancel := context.WithTimeout(r.ctx, requestTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, target, nil)
	if err != nil {
		return errors.New("invalid health check URL")
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		// url.Error contains the full URL, which may hold a token.
		if ue, ok := errors.AsType[*url.Error](err); ok {
			err = ue.Err
		}
		return err
	}
	defer func() { _ = resp.Body.Close() }()
	// Drain the body so that the connection can be reused.
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 64<<10))
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		return fmt.Errorf("unexpected HTTP status %d", resp.StatusCode)
	}
	return nil
}
