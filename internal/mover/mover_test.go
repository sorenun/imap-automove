package mover

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/emersion/go-imap/v2"

	"github.com/sorenun/imap-automove/internal/config"
	"github.com/sorenun/imap-automove/internal/mailbox"
)

var (
	start    = time.Date(2026, 12, 26, 12, 0, 0, 0, time.UTC)
	refused  = &imap.Error{Type: imap.StatusResponseTypeNo, Text: "refused"}
	lostConn = errors.New("connection lost")
)

// fake is an in-memory Session with controllable failures.
type fake struct {
	validity   uint32
	next       imap.UID
	source     []mailbox.Message
	target     []string
	move, del  bool
	noUIDNext  bool
	hideHeader bool

	copyErr, moveErr, deleteErr error
	applyBeforeErr              bool // perform the action, then return the error
	copies, deletes             int
}

func newFake() *fake { return &fake{validity: 1, next: 1, del: true} }

func header(from string, at time.Time, id string) string {
	return fmt.Sprintf("Received: by mx; %s\r\nFrom: %s\r\nMessage-ID: <%s>\r\n\r\n", at.Format(time.RFC1123Z), from, id)
}

func (f *fake) add(h string, internal time.Time) imap.UID {
	uid := f.next
	f.next++
	f.source = append(f.source, mailbox.Message{UID: uid, InternalDate: internal, Header: []byte(h)})
	return uid
}

func (f *fake) deliver(from string, at time.Time, id string) imap.UID {
	return f.add(header(from, at, id), at)
}

func (f *fake) remove(uid imap.UID) {
	f.source = slices.DeleteFunc(f.source, func(m mailbox.Message) bool { return m.UID == uid })
}

func (f *fake) CheckMailboxes() error { return nil }
func (f *fake) Select() (mailbox.State, error) {
	st := mailbox.State{UIDValidity: f.validity, UIDNext: f.next, NumMessages: uint32(len(f.source))}
	if f.noUIDNext {
		st.UIDNext = 0
	}
	return st, nil
}
func (f *fake) List(from imap.UID) (out []mailbox.Entry, _ error) {
	for _, m := range f.source {
		if m.UID >= from {
			out = append(out, m.Entry)
		}
	}
	return out, nil
}
func (f *fake) Fetch(uids []imap.UID) (out []mailbox.Message, _ error) {
	for _, m := range f.source {
		if slices.Contains(uids, m.UID) {
			if f.hideHeader {
				m.Header = nil
			}
			out = append(out, m)
		}
	}
	return out, nil
}
func (f *fake) transfer(uid imap.UID) {
	for _, m := range f.source {
		if m.UID == uid {
			f.target = append(f.target, string(m.Header))
		}
	}
}
func (f *fake) Move(uid imap.UID) error {
	if f.moveErr == nil || f.applyBeforeErr {
		f.transfer(uid)
		f.remove(uid)
	}
	return f.moveErr
}
func (f *fake) Copy(uid imap.UID) error {
	f.copies++
	if f.copyErr == nil || f.applyBeforeErr {
		f.transfer(uid)
	}
	return f.copyErr
}
func (f *fake) Delete(uid imap.UID) error {
	f.deletes++
	if f.deleteErr == nil {
		f.remove(uid)
	}
	return f.deleteErr
}
func (f *fake) CanMove() bool                             { return f.move }
func (f *fake) CanDelete() bool                           { return f.del }
func (f *fake) HasIdle() bool                             { return true }
func (f *fake) Wait(context.Context, time.Duration) error { return nil }
func (f *fake) Close()                                    {}

type harness struct {
	*Mover
	t     *testing.T
	f     *fake
	clock time.Time
}

func setup(t *testing.T, f *fake, change func(*Options)) *harness {
	opts := Options{Mode: config.ModeAll, Lookback: -time.Minute, MaxAge: 24 * time.Hour,
		Report: func(bool) {}, Log: slog.New(slog.DiscardHandler)}
	if change != nil {
		change(&opts)
	}
	h := &harness{Mover: New(opts), t: t, f: f, clock: start}
	h.now = func() time.Time { return h.clock }
	h.setStart(start)
	return h
}

func (h *harness) run() {
	h.t.Helper()
	if err := h.scan(context.Background(), h.f); err != nil {
		h.t.Fatal(err)
	}
}

func (h *harness) want(source, target int) {
	h.t.Helper()
	if len(h.f.source) != source || len(h.f.target) != target {
		h.t.Fatalf("source has %d and target has %d messages, want %d and %d", len(h.f.source), len(h.f.target), source, target)
	}
}

func TestMovesOnlyNewMessages(t *testing.T) {
	for _, move := range []bool{false, true} {
		f := newFake()
		f.move = move
		f.deliver("a@x.y", start.Add(-time.Minute), "old")
		h := setup(t, f, nil)
		h.run()
		h.want(1, 0)
		f.deliver("a@x.y", start.Add(time.Minute), "new")
		h.clock = start.Add(time.Minute)
		h.run()
		h.want(1, 1)
	}
}

func TestMessageBetweenStartAndFirstConnection(t *testing.T) {
	f := newFake()
	f.deliver("a@x.y", start.Add(-time.Minute), "before")
	f.deliver("a@x.y", start.Add(time.Minute), "between")
	h := setup(t, f, nil)
	h.clock = start.Add(2 * time.Minute)
	h.run()
	h.want(1, 1)
}

func TestLookback(t *testing.T) {
	for _, noUIDNext := range []bool{false, true} {
		f := newFake()
		f.noUIDNext = noUIDNext
		f.deliver("a@x.y", start.Add(-100*time.Hour), "ancient")
		f.deliver("a@x.y", start.Add(-11*time.Minute), "outside")
		f.deliver("a@x.y", start.Add(-9*time.Minute), "inside")
		h := setup(t, f, func(o *Options) { o.Lookback = 10 * time.Minute })
		h.run()
		h.want(2, 1)
		f.deliver("a@x.y", start, "new")
		h.run()
		h.want(2, 2)
	}
}

func TestWhitelist(t *testing.T) {
	f := newFake()
	h := setup(t, f, func(o *Options) {
		o.Mode, o.Domains = config.ModeDomainWhitelist, []string{"alias.example", "example.org"}
	})
	h.run()
	f.deliver("a@alias.example", start, "1")
	f.deliver("a@example.org", start, "2")
	f.deliver("a@notalias.example", start, "3")
	f.deliver(`"a@alias.example" <a@sub.alias.example>`, start, "4")
	h.run()
	h.want(2, 2)
}

func TestForgedSenderIsNotMoved(t *testing.T) {
	for _, mode := range []config.Mode{config.ModeAll, config.ModeDomainWhitelist} {
		f := newFake()
		h := setup(t, f, func(o *Options) {
			o.Mode, o.Domains = mode, []string{"alias.example"}
			o.AuthServers = []string{"mx.example.com"}
			o.CheckForwardedDMARC = true
		})
		h.run()
		const result = "Authentication-Results: mx.example.com; dmarc=%s header.from=alias.example\r\n"
		f.add(fmt.Sprintf(result, "pass")+header("a@alias.example", start, "genuine"), start)
		f.add(fmt.Sprintf(result, "fail")+header("a@alias.example", start, "forged"), start)
		f.deliver("a@alias.example", start, "no result")
		f.add(fmt.Sprintf(result, "pass")+"Authentication-Results: out1.alias.example; dmarc=fail header.from=shop.example\r\n"+
			header("shop_at_shop.example_me@alias.example", start, "forged before the alias service"), start)
		h.run()
		h.want(3, 1)
		if !strings.Contains(f.target[0], "<genuine>") {
			t.Errorf("wrong message moved: %s", f.target[0])
		}
	}
}

func TestForwardedFailureIsIgnoredByDefault(t *testing.T) {
	f := newFake()
	h := setup(t, f, func(o *Options) { o.AuthServers = []string{"mx.example.com"} })
	h.run()
	const result = "Authentication-Results: mx.example.com; dmarc=%s header.from=alias.example\r\n"
	f.add(fmt.Sprintf(result, "pass")+"Authentication-Results: out1.alias.example; dmarc=fail header.from=shop.example\r\n"+
		header("shop_at_shop.example_me@alias.example", start, "relayed"), start)
	f.add(fmt.Sprintf(result, "fail")+header("a@alias.example", start, "forged"), start)
	h.run()
	h.want(1, 1)
	if !strings.Contains(f.target[0], "<relayed>") {
		t.Errorf("wrong message moved: %s", f.target[0])
	}
}

func TestReturnedMessageIsIgnored(t *testing.T) {
	f := newFake()
	h := setup(t, f, nil)
	h.run()
	f.deliver("a@x.y", start, "1")
	h.run()
	h.want(0, 1)

	// It comes back under a new UID, now and again after its hash expired.
	for _, at := range []time.Duration{time.Hour, 24 * time.Hour, 24*time.Hour + time.Second, 72 * time.Hour} {
		h.clock = start.Add(at)
		uid := f.deliver("a@x.y", start, "1")
		h.run()
		h.want(1, 1)
		f.remove(uid)
	}
	if len(h.moved) != 0 {
		t.Error("hash was not forgotten after the max age")
	}
}

func TestReturnedMessageWithTimeAhead(t *testing.T) {
	f := newFake()
	h := setup(t, f, nil)
	h.run()
	f.deliver("a@x.y", start.Add(time.Hour), "1") // server clock is ahead
	h.run()
	h.want(0, 1)
	h.clock = start.Add(24*time.Hour + 30*time.Minute)
	f.deliver("a@x.y", start.Add(time.Hour), "1")
	h.run()
	h.want(1, 1)
}

func TestTooOldMessageIsNotMoved(t *testing.T) {
	f := newFake()
	h := setup(t, f, nil)
	h.run()
	f.deliver("a@x.y", start.Add(-24*time.Hour-time.Second), "old")
	f.deliver("a@x.y", start.Add(-24*time.Hour), "limit")
	h.run()
	h.want(1, 1)
}

func TestCopyFailureKeepsOriginal(t *testing.T) {
	f := newFake()
	h := setup(t, f, nil)
	h.run()
	f.deliver("a@x.y", start, "1")
	f.copyErr = refused
	h.run()
	h.want(1, 0)
	if f.deletes != 0 {
		t.Fatal("original deleted although the copy failed")
	}
	if h.stuck() {
		t.Error("a single failure must not be reported yet")
	}
	h.clock = start.Add(stuckAfter)
	if !h.stuck() {
		t.Error("a lasting failure must be reported")
	}
	f.copyErr = nil
	h.run()
	h.want(0, 1)
	if h.stuck() {
		t.Error("still reported after recovery")
	}
}

func TestDeleteFailureDoesNotCopyTwice(t *testing.T) {
	f := newFake()
	h := setup(t, f, nil)
	h.run()
	f.deliver("a@x.y", start, "1")
	f.deleteErr = refused
	h.run()
	h.want(1, 1)
	f.deleteErr = lostConn
	if err := h.scan(context.Background(), f); !errors.Is(err, lostConn) {
		t.Fatalf("got %v", err)
	}
	f.deleteErr = nil
	h.clock = start.Add(48 * time.Hour) // cleanup has no age limit
	h.run()
	h.want(0, 1)
	if f.copies != 1 {
		t.Errorf("copied %d times", f.copies)
	}
}

func TestCopyWithLostResponseIsRepeated(t *testing.T) {
	f := newFake()
	h := setup(t, f, nil)
	h.run()
	f.deliver("a@x.y", start, "1")
	f.copyErr, f.applyBeforeErr = lostConn, true
	if err := h.scan(context.Background(), f); !errors.Is(err, lostConn) {
		t.Fatalf("got %v", err)
	}
	f.copyErr = nil
	h.run()
	h.want(0, 2) // a duplicate is accepted, a loss is not
}

func TestMoveWithLostResponse(t *testing.T) {
	f := newFake()
	f.move = true
	h := setup(t, f, nil)
	h.run()
	f.deliver("a@x.y", start, "1")
	f.moveErr, f.applyBeforeErr = lostConn, true
	if err := h.scan(context.Background(), f); !errors.Is(err, lostConn) {
		t.Fatalf("got %v", err)
	}
	f.moveErr = nil
	h.run()
	f.deliver("a@x.y", start, "1")
	h.run()
	h.want(1, 1) // recognized as moved before
}

func TestWithoutUIDPlusOriginalStays(t *testing.T) {
	f := newFake()
	f.del = false
	h := setup(t, f, nil)
	h.run()
	f.deliver("a@x.y", start, "1")
	h.run()
	h.run()
	h.want(1, 1)
	if f.deletes != 0 {
		t.Error("nothing may be deleted without UIDPLUS")
	}
}

func TestUIDValidityChange(t *testing.T) {
	f := newFake()
	h := setup(t, f, nil)
	h.run()
	f.deliver("a@x.y", start, "1")
	f.deleteErr = refused
	h.run()
	h.want(1, 1)

	// UID 1 now belongs to an old message; the copied one has another UID.
	f.deleteErr = nil
	f.validity, f.next, f.source = 2, 1, nil
	f.deliver("a@x.y", start.Add(-time.Hour), "innocent")
	f.deliver("a@x.y", start, "1")
	f.deliver("a@x.y", start.Add(time.Second), "2")
	h.clock = start.Add(time.Minute)
	h.run()
	h.want(2, 2)
	if string(f.source[0].Header) != header("a@x.y", start.Add(-time.Hour), "innocent") {
		t.Error("a message with a reused UID was deleted")
	}
}

func TestDeletedFlagIsRespected(t *testing.T) {
	f := newFake()
	h := setup(t, f, nil)
	h.run()
	f.deliver("a@x.y", start, "1")
	f.source[0].Deleted = true
	h.run()
	h.want(1, 0)
}

func TestReadMessageIsNotMoved(t *testing.T) {
	f := newFake()
	h := setup(t, f, func(o *Options) { o.Lookback = time.Hour })
	f.deliver("a@x.y", start.Add(-time.Minute), "read before startup")
	f.source[0].Seen = true
	h.run()
	f.deliver("a@x.y", start, "read while running")
	f.source[1].Seen = true
	h.run()
	f.deliver("a@x.y", start, "unread")
	h.run()
	h.want(2, 1)
}

func TestMessageReadWhileRetrying(t *testing.T) {
	f := newFake()
	h := setup(t, f, nil)
	h.run()
	f.deliver("a@x.y", start, "1")
	f.copyErr = refused
	h.run()
	f.copyErr = nil
	f.source[0].Seen = true
	h.run()
	h.want(1, 0)

	// Once copied, the original must go even if it was read in the meantime.
	f.deliver("a@x.y", start, "2")
	f.deleteErr = refused
	h.run()
	h.want(2, 1)
	f.deleteErr = nil
	f.source[1].Seen = true
	h.run()
	h.want(1, 1)
}

func TestUnreadableHeaderIsRetried(t *testing.T) {
	f := newFake()
	h := setup(t, f, nil)
	h.run()
	f.deliver("a@x.y", start, "1")
	f.hideHeader = true
	h.run()
	h.want(1, 0)
	f.hideHeader = false
	h.run()
	h.want(0, 1)
}

func TestDryRunChangesNothing(t *testing.T) {
	f := newFake()
	h := setup(t, f, func(o *Options) { o.DryRun = true })
	h.run()
	f.deliver("a@x.y", start, "1")
	h.run()
	h.want(1, 0)
	if len(h.pending) != 0 {
		t.Error("message would be logged again and again")
	}
}

func TestRunReportsLoginFailureAndBacksOff(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var reports []bool
	var waits []time.Duration
	h := setup(t, newFake(), func(o *Options) {
		o.Report = func(up bool) { reports = append(reports, up) }
		o.Connect = func(context.Context) (Session, error) { return nil, fmt.Errorf("x: %w", mailbox.ErrAuth) }
	})
	h.sleep = func(_ context.Context, d time.Duration) {
		if waits = append(waits, d); len(waits) == 6 {
			cancel()
		}
	}
	if err := h.Run(ctx); err != nil {
		t.Fatal(err)
	}
	want := []time.Duration{1, 2, 4, 8, 15, 15}
	for i := range want {
		if waits[i] != want[i]*time.Minute {
			t.Errorf("wait %d = %s, want %d minutes", i, waits[i], want[i])
		}
	}
	if len(reports) != 6 || slices.Contains(reports, true) {
		t.Errorf("reports = %v", reports)
	}
}
