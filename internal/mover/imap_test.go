package mover

import (
	"context"
	"errors"
	"io"
	stdlog "log"
	"log/slog"
	"net"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/emersion/go-imap/v2"
	"github.com/emersion/go-imap/v2/imapserver"
	"github.com/emersion/go-imap/v2/imapserver/imapmemserver"

	"github.com/sorenun/imap-automove/internal/config"
	"github.com/sorenun/imap-automove/internal/mailbox"
)

// server is a real IMAP server on a local port, with controllable failures.
type server struct {
	t        *testing.T
	user     *imapmemserver.User
	addr     string
	failCopy atomic.Bool
	hangCopy atomic.Bool

	mu    sync.Mutex
	conns []net.Conn
}

type session struct {
	*imapmemserver.UserSession
	srv *server
}

func (s *session) Login(u, p string) error {
	if u != "user" || p != "pass" {
		return &imap.Error{Type: imap.StatusResponseTypeNo, Code: imap.ResponseCodeAuthenticationFailed, Text: "no"}
	}
	return nil
}

func (s *session) Copy(set imap.NumSet, dest string) (*imap.CopyData, error) {
	if s.srv.hangCopy.Load() {
		time.Sleep(700 * time.Millisecond)
		return nil, errors.New("too late")
	}
	if s.srv.failCopy.Load() {
		return nil, &imap.Error{Type: imap.StatusResponseTypeNo, Text: "over quota"}
	}
	return s.UserSession.Copy(set, dest)
}

func startServer(t *testing.T, caps ...imap.Cap) *server {
	srv := &server{t: t, user: imapmemserver.NewUser("user", "pass")}
	for _, name := range []string{"INBOX", "Junk"} {
		if err := srv.user.Create(name, nil); err != nil {
			t.Fatal(err)
		}
	}
	set := imap.CapSet{imap.CapIMAP4rev1: {}}
	for _, c := range caps {
		set[c] = struct{}{}
	}
	is := imapserver.New(&imapserver.Options{
		NewSession: func(*imapserver.Conn) (imapserver.Session, *imapserver.GreetingData, error) {
			return &session{imapmemserver.NewUserSession(srv.user), srv}, nil, nil
		},
		Caps: set, InsecureAuth: true, Logger: stdlog.New(io.Discard, "", 0),
	})
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	srv.addr = ln.Addr().String()
	go func() { _ = is.Serve(ln) }()
	t.Cleanup(func() { _ = is.Close() })
	return srv
}

func (s *server) deliver(box, id string, flags ...imap.Flag) {
	s.t.Helper()
	body := header("a@alias.example", time.Now(), id) + "Hello\r\n"
	if _, err := s.user.Append(box, literal{strings.NewReader(body)}, &imap.AppendOptions{Flags: flags}); err != nil {
		s.t.Fatal(err)
	}
}

type literal struct{ *strings.Reader }

func (l literal) Size() int64 { return l.Reader.Size() }

func (s *server) count(box string) (total, unseen uint32) {
	s.t.Helper()
	d, err := s.user.Status(box, &imap.StatusOptions{NumMessages: true, NumUnseen: true})
	if err != nil {
		s.t.Fatal(err)
	}
	return *d.NumMessages, *d.NumUnseen
}

func (s *server) eventually(source, target uint32) {
	s.t.Helper()
	deadline := time.Now().Add(8 * time.Second)
	for {
		src, _ := s.count("Junk")
		dst, _ := s.count("INBOX")
		if src == source && dst == target {
			return
		}
		if time.Now().After(deadline) {
			s.t.Fatalf("source has %d and target has %d messages, want %d and %d", src, dst, source, target)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func (s *server) dropConnections() {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, c := range s.conns {
		_ = c.Close()
	}
	s.conns = nil
}

func (s *server) options(password, target string) mailbox.Options {
	return mailbox.Options{
		Username: "user", Password: password, Source: "Junk", Target: target,
		Timeout: 300 * time.Millisecond,
		Dial: func(ctx context.Context) (net.Conn, error) {
			c, err := (&net.Dialer{}).DialContext(ctx, "tcp", s.addr)
			if err == nil {
				s.mu.Lock()
				s.conns = append(s.conns, c)
				s.mu.Unlock()
			}
			return c, err
		},
	}
}

// startMover runs a mover until the test ends. The returned channel receives a
// value after each successful scan.
func startMover(t *testing.T, s *server, poll time.Duration) <-chan bool {
	reports := make(chan bool, 1000)
	m := New(Options{
		Mode: config.ModeDomainWhitelist, Domains: []string{"alias.example"},
		Lookback: -time.Minute, MaxAge: time.Hour,
		Report: func(up bool) { reports <- up },
		Log:    slog.New(slog.NewTextHandler(testWriter{t}, nil)),
		Connect: func(ctx context.Context) (Session, error) {
			return connect(ctx, s.options("pass", "INBOX"))
		},
	})
	m.setStart(time.Now().Add(-2 * time.Second))
	m.poll = poll
	m.sleep = func(context.Context, time.Duration) { time.Sleep(20 * time.Millisecond) }
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- m.Run(ctx) }()
	t.Cleanup(func() {
		cancel()
		select {
		case err := <-done:
			if err != nil {
				t.Errorf("Run returned %v", err)
			}
		case <-time.After(5 * time.Second):
			t.Error("Run did not stop")
		}
	})
	select {
	case <-reports:
	case <-time.After(5 * time.Second):
		t.Fatal("no successful scan")
	}
	return reports
}

func connect(ctx context.Context, o mailbox.Options) (Session, error) {
	c, err := mailbox.Connect(ctx, o)
	if err != nil {
		return nil, err
	}
	return c, nil
}

type testWriter struct{ t *testing.T }

func (w testWriter) Write(p []byte) (int, error) {
	w.t.Log(strings.TrimSpace(string(p)))
	return len(p), nil
}

// Runs against a server without MOVE and one with it.
func TestIMAPMovesPromptly(t *testing.T) {
	for name, caps := range map[string][]imap.Cap{
		"copy and delete": {imap.CapUIDPlus},
		"move":            {imap.CapUIDPlus, imap.CapMove},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			s := startServer(t, caps...)
			// Marked as deleted by someone else: must survive our expunge.
			s.deliver("Junk", "other", imap.FlagDeleted)
			s.deliver("Junk", "read", imap.FlagSeen)
			startMover(t, s, time.Hour)
			time.Sleep(300 * time.Millisecond) // let IDLE begin
			s.deliver("Junk", "1")
			s.eventually(2, 1) // can only be noticed through IDLE
			if _, unseen := s.count("INBOX"); unseen != 1 {
				t.Error("moved message is not unread any more")
			}
		})
	}
}

func TestIMAPReconnect(t *testing.T) {
	t.Parallel()
	s := startServer(t, imap.CapUIDPlus)
	startMover(t, s, 50*time.Millisecond)
	s.dropConnections()
	s.deliver("Junk", "while disconnected")
	s.eventually(0, 1)
}

func TestIMAPCopyRefused(t *testing.T) {
	t.Parallel()
	s := startServer(t, imap.CapUIDPlus)
	reports := startMover(t, s, 50*time.Millisecond)
	s.failCopy.Store(true)
	s.deliver("Junk", "1")
	for range 5 {
		<-reports
	}
	s.eventually(1, 0)
	s.failCopy.Store(false)
	s.eventually(0, 1)
}

func TestIMAPUnresponsiveServer(t *testing.T) {
	t.Parallel()
	s := startServer(t, imap.CapUIDPlus)
	startMover(t, s, 50*time.Millisecond)
	s.hangCopy.Store(true)
	s.deliver("Junk", "1")
	time.Sleep(500 * time.Millisecond) // longer than the operation timeout
	s.eventually(1, 0)
	s.hangCopy.Store(false)
	s.eventually(0, 1)
}

func TestIMAPStartupErrors(t *testing.T) {
	t.Parallel()
	s := startServer(t, imap.CapUIDPlus)
	if _, err := connect(context.Background(), s.options("wrong", "INBOX")); !errors.Is(err, mailbox.ErrAuth) {
		t.Errorf("wrong password: got %v", err)
	}
	m := New(Options{Mode: config.ModeAll, MaxAge: time.Hour, Report: func(bool) {}, Log: slog.New(slog.DiscardHandler),
		Connect: func(ctx context.Context) (Session, error) { return connect(ctx, s.options("pass", "Missing")) }})
	if err := m.Run(context.Background()); !errors.Is(err, mailbox.ErrNoMailbox) {
		t.Errorf("missing mailbox: got %v", err)
	}
}
