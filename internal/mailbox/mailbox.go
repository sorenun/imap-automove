// Package mailbox wraps one IMAP connection with the few operations the mover
// needs. Every operation has a time limit, because the IMAP library itself
// waits for command responses forever.
package mailbox

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"net"
	"strconv"
	"sync/atomic"
	"time"

	"github.com/emersion/go-imap/v2"
	"github.com/emersion/go-imap/v2/imapclient"
)

var (
	// ErrAuth means that the server rejected the credentials.
	ErrAuth = errors.New("login rejected")
	// ErrNoMailbox means that a configured mailbox does not exist.
	ErrNoMailbox = errors.New("mailbox does not exist")
)

// Options configures a connection.
type Options struct {
	Host, Username, Password string
	Port                     int
	Source, Target           string

	// Timeout limits each IMAP operation.
	Timeout time.Duration
	// Dial replaces the TLS dialer in tests.
	Dial func(ctx context.Context) (net.Conn, error)
}

// State describes the selected source mailbox.
type State struct {
	UIDValidity uint32
	UIDNext     imap.UID // zero if the server did not report it
	NumMessages uint32
}

// Entry is a message listing without its header.
type Entry struct {
	UID          imap.UID
	InternalDate time.Time
}

// Message is a message with its raw header.
type Message struct {
	Entry
	Deleted bool
	Seen    bool
	Header  []byte // empty if the server returned none
}

// Conn is an authenticated connection. It is not safe for concurrent use.
type Conn struct {
	opts    Options
	conn    net.Conn
	client  *imapclient.Client
	changed chan struct{}

	hasMove, hasUIDPlus, hasIdle bool
}

// Connect dials the server and logs in.
func Connect(ctx context.Context, opts Options) (*Conn, error) {
	dial := opts.Dial
	if dial == nil {
		dial = func(ctx context.Context) (net.Conn, error) {
			d := tls.Dialer{Config: &tls.Config{ServerName: opts.Host, MinVersion: tls.VersionTLS12}}
			return d.DialContext(ctx, "tcp", net.JoinHostPort(opts.Host, strconv.Itoa(opts.Port)))
		}
	}
	dialCtx, cancel := context.WithTimeout(ctx, opts.Timeout)
	defer cancel()
	nc, err := dial(dialCtx)
	if err != nil {
		return nil, fmt.Errorf("connect: %w", err)
	}

	c := &Conn{opts: opts, conn: nc, changed: make(chan struct{}, 1)}
	c.client = imapclient.New(nc, &imapclient.Options{
		UnilateralDataHandler: &imapclient.UnilateralDataHandler{
			Mailbox: func(data *imapclient.UnilateralDataMailbox) {
				if data.NumMessages != nil {
					select {
					case c.changed <- struct{}{}:
					default:
					}
				}
			},
		},
	})
	if err := c.login(); err != nil {
		c.Close()
		return nil, err
	}
	return c, nil
}

func (c *Conn) login() error {
	if err := c.do("greeting", c.client.WaitGreeting); err != nil {
		return err
	}
	err := c.do("login", c.client.Login(c.opts.Username, c.opts.Password).Wait)
	if err != nil {
		var ie *imap.Error
		if errors.As(err, &ie) && ie.Type == imap.StatusResponseTypeNo && ie.Code != imap.ResponseCodeUnavailable {
			return fmt.Errorf("%w: %w", ErrAuth, err)
		}
		return err
	}
	// Servers may offer more capabilities after login, so ask again.
	return c.do("capability", func() error {
		caps, err := c.client.Capability().Wait()
		c.hasMove = caps.Has(imap.CapMove)
		c.hasUIDPlus = caps.Has(imap.CapUIDPlus)
		c.hasIdle = caps.Has(imap.CapIdle)
		return err
	})
}

// Close drops the connection.
func (c *Conn) Close() { _ = c.client.Close() }

// CanMove reports whether MOVE is supported.
func (c *Conn) CanMove() bool { return c.hasMove }

// CanDelete reports whether a single message can be removed safely.
func (c *Conn) CanDelete() bool { return c.hasUIDPlus }

// HasIdle reports whether the server announces new messages.
func (c *Conn) HasIdle() bool { return c.hasIdle }

// IsRejection reports whether the server answered a command with a refusal, as
// opposed to the connection being broken.
func IsRejection(err error) bool {
	var ie *imap.Error
	return errors.As(err, &ie) && (ie.Type == imap.StatusResponseTypeNo || ie.Type == imap.StatusResponseTypeBad)
}

// do runs one operation and breaks the connection when it takes too long,
// which makes the pending command return.
func (c *Conn) do(name string, fn func() error) error {
	var timedOut atomic.Bool
	timer := time.AfterFunc(c.opts.Timeout, func() {
		timedOut.Store(true)
		_ = c.conn.Close()
	})
	defer timer.Stop()
	err := fn()
	if err != nil {
		if timedOut.Load() {
			return fmt.Errorf("%s: no response within %s", name, c.opts.Timeout)
		}
		return fmt.Errorf("%s: %w", name, err)
	}
	return nil
}

// CheckMailboxes returns ErrNoMailbox if the source or target is missing.
func (c *Conn) CheckMailboxes() error {
	for _, name := range []string{c.opts.Source, c.opts.Target} {
		var list []*imap.ListData
		err := c.do("list", func() (err error) {
			list, err = c.client.List("", name, nil).Collect()
			return err
		})
		if err != nil {
			return err
		}
		if len(list) == 0 {
			return fmt.Errorf("%w: %q", ErrNoMailbox, name)
		}
	}
	return nil
}

// Select opens the source mailbox, or refreshes it if already open.
func (c *Conn) Select() (State, error) {
	// Messages announced before this point are covered by the new selection.
	select {
	case <-c.changed:
	default:
	}
	var data *imap.SelectData
	err := c.do("select", func() (err error) {
		data, err = c.client.Select(c.opts.Source, nil).Wait()
		return err
	})
	if err != nil {
		return State{}, err
	}
	if data.ReadOnly {
		return State{}, errors.New("select: source mailbox is read-only")
	}
	return State{UIDValidity: data.UIDValidity, UIDNext: data.UIDNext, NumMessages: data.NumMessages}, nil
}

// List returns all messages whose UID is from or higher.
func (c *Conn) List(from imap.UID) ([]Entry, error) {
	var set imap.UIDSet
	set.AddRange(from, 0) // zero stands for "*"
	msgs, err := c.fetch(set, &imap.FetchOptions{UID: true, InternalDate: true})
	if err != nil {
		return nil, err
	}
	var out []Entry
	for _, m := range msgs {
		// "n:*" always includes the last message, even when it is below n.
		if m.UID >= from {
			out = append(out, Entry{UID: m.UID, InternalDate: m.InternalDate})
		}
	}
	return out, nil
}

// Fetch returns the headers of the given messages without marking them read.
// Messages that no longer exist are absent from the result.
func (c *Conn) Fetch(uids []imap.UID) ([]Message, error) {
	section := &imap.FetchItemBodySection{Specifier: imap.PartSpecifierHeader, Peek: true}
	msgs, err := c.fetch(imap.UIDSetNum(uids...), &imap.FetchOptions{
		UID: true, InternalDate: true, Flags: true,
		BodySection: []*imap.FetchItemBodySection{section},
	})
	if err != nil {
		return nil, err
	}
	var out []Message
	for _, m := range msgs {
		msg := Message{
			UID:          m.UID,
			InternalDate: m.InternalDate,
			Header:       m.FindBodySection(section),
		}
		for _, f := range m.Flags {
			msg.Deleted = msg.Deleted || f == imap.FlagDeleted
			msg.Seen = msg.Seen || f == imap.FlagSeen
		}
		out = append(out, msg)
	}
	return out, nil
}

func (c *Conn) fetch(set imap.UIDSet, opts *imap.FetchOptions) (msgs []*imapclient.FetchMessageBuffer, err error) {
	err = c.do("fetch", func() (err error) {
		msgs, err = c.client.Fetch(set, opts).Collect()
		return err
	})
	return msgs, err
}

// Move moves one message atomically. It requires CanMove.
func (c *Conn) Move(uid imap.UID) error {
	return c.do("move", func() error {
		// Without MOVE the library sends COPY and EXPUNGE together and would
		// delete the message even if the copy failed.
		if !c.client.Caps().Has(imap.CapMove) {
			return errors.New("MOVE is not available")
		}
		_, err := c.client.Move(imap.UIDSetNum(uid), c.opts.Target).Wait()
		return err
	})
}

// Copy copies one message to the target, and returns nil only after the server
// has confirmed it.
func (c *Conn) Copy(uid imap.UID) error {
	return c.do("copy", func() error {
		_, err := c.client.Copy(imap.UIDSetNum(uid), c.opts.Target).Wait()
		return err
	})
}

// Delete permanently removes one message from the source, and nothing else. It
// requires CanDelete.
func (c *Conn) Delete(uid imap.UID) error {
	set := imap.UIDSetNum(uid)
	err := c.do("mark deleted", func() error {
		return c.client.Store(set, &imap.StoreFlags{
			Op: imap.StoreFlagsAdd, Silent: true, Flags: []imap.Flag{imap.FlagDeleted},
		}, nil).Close()
	})
	if err != nil {
		return err
	}
	return c.do("expunge", func() error { return c.client.UIDExpunge(set).Close() })
}

// Wait returns when the server announces a change, when d has passed, or when
// ctx is done. It returns an error only if the connection broke.
func (c *Conn) Wait(ctx context.Context, d time.Duration) error {
	timer := time.NewTimer(d)
	defer timer.Stop()

	var idle *imapclient.IdleCommand
	if c.hasIdle {
		if err := c.do("idle", func() (err error) {
			idle, err = c.client.Idle()
			return err
		}); err != nil {
			return err
		}
	}
	select {
	case <-ctx.Done():
	case <-timer.C:
	case <-c.changed:
	case <-c.client.Closed():
		return errors.New("connection closed by server")
	}
	if idle == nil {
		return nil
	}
	return c.do("end idle", func() error {
		if err := idle.Close(); err != nil {
			return err
		}
		return idle.Wait()
	})
}
