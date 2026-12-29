// Package mover moves newly arrived messages from one mailbox to another. All
// of its state is kept in memory.
package mover

import (
	"context"
	"errors"
	"log/slog"
	"maps"
	"slices"
	"time"

	"github.com/emersion/go-imap/v2"

	"github.com/sorenun/imap-automove/internal/config"
	"github.com/sorenun/imap-automove/internal/mailbox"
	"github.com/sorenun/imap-automove/internal/message"
)

const (
	// pollInterval bounds the delay for messages that the server does not
	// announce, for example those arriving just before IDLE starts.
	pollInterval = time.Minute
	// stuckAfter is how long a message may fail to move before the program is
	// reported as unhealthy.
	stuckAfter = 5 * time.Minute
	// maxMissing is how many scans in a row a message must be absent from
	// before it is considered gone.
	maxMissing = 3
	batchSize  = 25

	retryMin, retryMax         = 2 * time.Second, time.Minute
	authRetryMin, authRetryMax = time.Minute, 15 * time.Minute
)

// Session is one connection to the server.
type Session interface {
	CheckMailboxes() error
	Select() (mailbox.State, error)
	List(from imap.UID) ([]mailbox.Entry, error)
	Fetch(uids []imap.UID) ([]mailbox.Message, error)
	Move(uid imap.UID) error
	Copy(uid imap.UID) error
	Delete(uid imap.UID) error
	CanMove() bool
	CanDelete() bool
	HasIdle() bool
	Wait(ctx context.Context, d time.Duration) error
	Close()
}

// Options configures a Mover.
type Options struct {
	Mode    config.Mode
	Domains []string
	// AuthServers are trusted to verify senders. If empty, nothing is verified.
	AuthServers []string
	// CheckForwardedDMARC also skips messages that failed DMARC at a server
	// before the trusted ones.
	CheckForwardedDMARC bool
	Lookback            time.Duration
	MaxAge              time.Duration
	DryRun              bool

	Connect func(ctx context.Context) (Session, error)
	Report  func(up bool)
	Log     *slog.Logger
}

// Mover holds the state that survives reconnects but not restarts.
type Mover struct {
	opts Options
	now  func() time.Time
	poll time.Duration
	// sleep waits between connection attempts.
	sleep func(ctx context.Context, d time.Duration)

	// cutoff applies to messages that were already present at the first scan.
	cutoff time.Time

	mailboxesChecked bool
	initialized      bool
	uidValidity      uint32
	nextUID          imap.UID
	pending          map[imap.UID]*item
	moved            map[message.Hash]time.Time // value is the expiry
}

// item is a message that still needs work.
type item struct {
	cutoff       time.Time // zero for messages that arrived while running
	firstSeen    time.Time
	failingSince time.Time
	missing      int

	// attempted is set before MOVE is sent, to tell a completed move from a
	// vanished message if the response is lost.
	attempted bool
	hash      message.Hash
	expiry    time.Time

	// copied means only the original is left to delete.
	copied bool
}

// New creates a Mover. The current time counts as the program start.
func New(opts Options) *Mover {
	m := &Mover{
		opts:    opts,
		now:     time.Now,
		poll:    pollInterval,
		pending: map[imap.UID]*item{},
		moved:   map[message.Hash]time.Time{},
		sleep: func(ctx context.Context, d time.Duration) {
			select {
			case <-ctx.Done():
			case <-time.After(d):
			}
		},
	}
	m.setStart(m.now())
	return m
}

func (m *Mover) setStart(start time.Time) {
	// Mail headers have a resolution of one second.
	m.cutoff = start.Truncate(time.Second).Add(-max(m.opts.Lookback, 0))
}

// Run works until ctx is done. It returns an error only if a configured
// mailbox does not exist at startup.
func (m *Mover) Run(ctx context.Context) error {
	retry, authRetry := retryMin, authRetryMin
	for ctx.Err() == nil {
		scanned, err := m.session(ctx)
		if ctx.Err() != nil {
			break
		}
		if scanned {
			retry, authRetry = retryMin, authRetryMin
		}
		switch {
		case errors.Is(err, mailbox.ErrNoMailbox):
			m.opts.Report(false)
			return err
		case errors.Is(err, mailbox.ErrAuth):
			m.opts.Report(false)
			m.opts.Log.Error("login failed", "error", err, "retry_in", authRetry)
			m.sleep(ctx, authRetry)
			authRetry = min(authRetry*2, authRetryMax)
		default:
			m.opts.Log.Warn("connection lost", "error", err, "retry_in", retry)
			m.sleep(ctx, retry)
			retry = min(retry*2, retryMax)
		}
	}
	return nil
}

// session runs one connection until it fails. It reports whether at least one
// scan succeeded.
func (m *Mover) session(ctx context.Context) (scanned bool, err error) {
	s, err := m.opts.Connect(ctx)
	if err != nil {
		return false, err
	}
	defer s.Close()
	m.opts.Log.Info("connected", "move", s.CanMove(), "uidplus", s.CanDelete(), "idle", s.HasIdle())
	if !s.CanMove() && !s.CanDelete() {
		m.opts.Log.Warn("server supports neither MOVE nor UIDPLUS; originals will be left in the source mailbox")
	}
	if !m.mailboxesChecked {
		if err := s.CheckMailboxes(); err != nil {
			return false, err
		}
		m.mailboxesChecked = true
	}
	for {
		if err := m.scan(ctx, s); err != nil {
			return scanned, err
		}
		if ctx.Err() != nil {
			return scanned, ctx.Err()
		}
		scanned = true
		m.opts.Report(!m.stuck())
		if err := s.Wait(ctx, m.poll); err != nil {
			return scanned, err
		}
		if ctx.Err() != nil {
			return scanned, ctx.Err()
		}
	}
}

// stuck reports whether a message has been failing for too long.
func (m *Mover) stuck() bool {
	for _, it := range m.pending {
		if !it.failingSince.IsZero() && m.now().Sub(it.failingSince) >= stuckAfter {
			return true
		}
	}
	return false
}

// scan finds new messages and handles everything pending. It returns an error
// only if the connection is no longer usable.
func (m *Mover) scan(ctx context.Context, s Session) error {
	now := m.now()
	maps.DeleteFunc(m.moved, func(_ message.Hash, expiry time.Time) bool { return now.After(expiry) })

	state, err := s.Select()
	if err != nil {
		return err
	}
	if m.initialized && state.UIDValidity != m.uidValidity {
		// Old UIDs may now belong to other messages, so none may be reused.
		m.opts.Log.Warn("mailbox UIDs were reset; checking recent messages again", "dropped", len(m.pending))
		clear(m.pending)
		m.initialized = false
	}
	if err := m.discover(s, state); err != nil {
		return err
	}

	uids := slices.Sorted(maps.Keys(m.pending))
	for batch := range slices.Chunk(uids, batchSize) {
		if err := m.process(ctx, s, batch); err != nil {
			return err
		}
	}
	return nil
}

// discover adds messages that were not seen before to the pending ones.
func (m *Mover) discover(s Session, state mailbox.State) error {
	from := m.nextUID
	if !m.initialized {
		from = 1
	}
	var entries []mailbox.Entry
	if state.NumMessages > 0 {
		var err error
		if entries, err = s.List(from); err != nil {
			return err
		}
	}

	next := from
	if !m.initialized {
		next = max(next, state.UIDNext)
	}
	for _, e := range entries {
		it := &item{firstSeen: m.now()}
		// Messages below UIDNEXT were there before the first scan.
		if !m.initialized && (state.UIDNext == 0 || e.UID < state.UIDNext) {
			it.cutoff = m.cutoff
			// Skip clearly old messages without fetching their headers. The
			// margin allows for a header time that differs from this one.
			if !e.InternalDate.IsZero() && e.InternalDate.Before(m.cutoff.Add(-48*time.Hour)) {
				it = nil
			}
		}
		if it != nil {
			m.pending[e.UID] = it
		}
		next = max(next, e.UID+1)
	}
	m.nextUID = next
	m.uidValidity = state.UIDValidity
	m.initialized = true
	return nil
}

func (m *Mover) process(ctx context.Context, s Session, uids []imap.UID) error {
	msgs, err := s.Fetch(uids)
	if err != nil {
		return err
	}
	found := make(map[imap.UID]mailbox.Message, len(msgs))
	for _, msg := range msgs {
		found[msg.UID] = msg
	}
	for _, uid := range uids {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		it := m.pending[uid]
		msg, ok := found[uid]
		if !ok {
			m.handleMissing(uid, it)
			continue
		}
		it.missing = 0
		if it.copied {
			err = m.deleteOriginal(s, uid, it)
		} else {
			err = m.handle(s, it, msg)
		}
		if err != nil {
			return err
		}
	}
	return nil
}

func (m *Mover) handleMissing(uid imap.UID, it *item) {
	if it.attempted {
		// The response to MOVE was lost, but the message did leave.
		m.moved[it.hash] = it.expiry
		m.opts.Log.Info("message moved", "uid", uid, "note", "confirmed after reconnect")
		delete(m.pending, uid)
		return
	}
	if it.missing++; it.missing >= maxMissing || it.copied {
		m.opts.Log.Info("message is gone from the source mailbox", "uid", uid)
		delete(m.pending, uid)
	}
}

// handle decides about one message and moves it if needed.
func (m *Mover) handle(s Session, it *item, msg mailbox.Message) error {
	log := m.opts.Log.With("uid", msg.UID)
	now := m.now()
	skip := func(reason string, args ...any) error {
		log.Info("message skipped", append([]any{"reason", reason}, args...)...)
		delete(m.pending, msg.UID)
		return nil
	}

	if msg.Deleted {
		return skip("already marked as deleted")
	}
	if msg.Seen {
		return skip("already read")
	}
	if len(msg.Header) == 0 {
		if now.Sub(it.firstSeen) > m.opts.MaxAge {
			log.Error("giving up on message: its header could not be read")
			delete(m.pending, msg.UID)
			return nil
		}
		log.Warn("message header could not be read; will retry")
		m.markFailing(it)
		return nil
	}

	info := message.Parse(msg.Header)
	received, source := info.Time(msg.InternalDate)
	if received.IsZero() {
		received = it.firstSeen
		log.Warn("message has no usable time; using the time it was first seen")
	}
	if received.Before(it.cutoff) {
		// Expected for old messages at startup, so not worth a log line.
		delete(m.pending, msg.UID)
		return nil
	}
	if _, ok := m.moved[info.Hash]; ok {
		return skip("moved before")
	}
	if now.Sub(received) > m.opts.MaxAge {
		if !it.failingSince.IsZero() {
			log.Error("giving up on message: it could not be moved in time", "failing_since", it.failingSince)
		}
		return skip("too old", "received", received, "time_source", source)
	}
	if m.opts.Mode == config.ModeDomainWhitelist &&
		!slices.ContainsFunc(info.FromDomains, func(d string) bool { return slices.Contains(m.opts.Domains, d) }) {
		return skip("sender domain not in whitelist", "from_domains", info.FromDomains)
	}
	if len(m.opts.AuthServers) > 0 && !info.Authenticated(m.opts.AuthServers, m.opts.CheckForwardedDMARC) {
		return skip("sender not verified", "from_domains", info.FromDomains, "auth_servers", info.AuthServers(),
			"dmarc_failed_by", info.DMARCFailedBy())
	}

	log = log.With("from_domains", info.FromDomains, "auth_servers", info.AuthServers(), "received", received, "time_source", source)
	if m.opts.DryRun {
		log.Info("message would be moved (dry run)")
		delete(m.pending, msg.UID)
		return nil
	}

	it.hash = info.Hash
	// Outlive the message's own age limit, so that a forgotten message is
	// always too old to be moved again.
	it.expiry = now
	if received.After(now) {
		it.expiry = received
	}
	it.expiry = it.expiry.Add(m.opts.MaxAge)

	if s.CanMove() {
		it.attempted = true
		if err := s.Move(msg.UID); err != nil {
			if mailbox.IsRejection(err) {
				it.attempted = false
			}
			return m.failed(it, "move failed", msg.UID, err)
		}
		m.moved[it.hash] = it.expiry
		delete(m.pending, msg.UID)
		log.Info("message moved")
		return nil
	}

	if err := s.Copy(msg.UID); err != nil {
		return m.failed(it, "copy failed", msg.UID, err)
	}
	m.moved[it.hash] = it.expiry
	it.copied = true
	it.failingSince = time.Time{}
	log.Info("message copied")
	if !s.CanDelete() {
		delete(m.pending, msg.UID)
		return nil
	}
	return m.deleteOriginal(s, msg.UID, it)
}

// deleteOriginal removes a message whose copy the server has confirmed.
func (m *Mover) deleteOriginal(s Session, uid imap.UID, it *item) error {
	if !s.CanDelete() {
		m.opts.Log.Warn("original cannot be deleted safely; leaving it", "uid", uid)
		delete(m.pending, uid)
		return nil
	}
	if err := s.Delete(uid); err != nil {
		return m.failed(it, "deleting the original failed", uid, err)
	}
	delete(m.pending, uid)
	m.opts.Log.Info("original deleted", "uid", uid)
	return nil
}

// failed keeps the message for a later attempt. It passes the error on if the
// connection has to be replaced.
func (m *Mover) failed(it *item, what string, uid imap.UID, err error) error {
	m.markFailing(it)
	if mailbox.IsRejection(err) {
		m.opts.Log.Warn(what+"; will retry", "uid", uid, "error", err)
		return nil
	}
	return err
}

func (m *Mover) markFailing(it *item) {
	if it.failingSince.IsZero() {
		it.failingSince = m.now()
	}
}
