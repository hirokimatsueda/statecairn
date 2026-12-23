package main

import (
	"context"
	"errors"
	"fmt"
	"net"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
)

// closedAddr returns a local address nothing listens on.
func closedAddr(t *testing.T) string {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := l.Addr().String()
	l.Close()
	return addr
}

func TestUnreachable(t *testing.T) {
	// A refused connection, as pgx reports it.
	_, refused := pgx.Connect(context.Background(), "postgres://u:p@"+closedAddr(t)+"/db?sslmode=disable&connect_timeout=5")
	if refused == nil {
		t.Fatal("connect to a closed port succeeded")
	}
	for _, c := range []struct {
		name string
		err  error
		want bool
	}{
		{"refused", refused, true},
		{"dns", fmt.Errorf("x: %w", &net.DNSError{Err: "no such host", Name: "postgres.example.com"}), true},
		{"timeout", fmt.Errorf("x: %w", context.DeadlineExceeded), true},
		// An answer from the server (here: wrong password) is final, even
		// when wrapped together with a network error.
		{"server", &pgconn.PgError{Code: "28P01"}, false},
		{"server and network", errors.Join(&pgconn.PgError{Code: "28P01"}, &net.OpError{Op: "dial"}), false},
		{"other", errors.New("cannot parse the connection string"), false},
	} {
		if got := unreachable(c.err); got != c.want {
			t.Errorf("%s: unreachable(%v) = %v, want %v", c.name, c.err, got, c.want)
		}
	}
}

func TestWaitReachable(t *testing.T) {
	refused := &net.OpError{Op: "dial", Err: errors.New("connection refused")}
	ms := time.Millisecond

	t.Run("reachable after a while", func(t *testing.T) {
		calls, retries := 0, 0
		v, err := waitReachable(context.Background(), time.Second, ms, time.Second, func(context.Context) (int, error) {
			calls++
			if calls < 3 {
				return 0, refused
			}
			return 7, nil
		}, func(error) { retries++ })
		if err != nil || v != 7 || calls != 3 || retries != 2 {
			t.Errorf("v=%d err=%v calls=%d retries=%d", v, err, calls, retries)
		}
	})

	t.Run("other errors at once", func(t *testing.T) {
		calls := 0
		want := &pgconn.PgError{Code: "28P01"}
		_, err := waitReachable(context.Background(), time.Second, ms, time.Second, func(context.Context) (int, error) {
			calls++
			return 0, want
		}, func(error) {})
		if !errors.Is(err, want) || calls != 1 {
			t.Errorf("err=%v calls=%d", err, calls)
		}
	})

	t.Run("gives up", func(t *testing.T) {
		calls := 0
		start := time.Now()
		_, err := waitReachable(context.Background(), 50*ms, 10*ms, time.Second, func(context.Context) (int, error) {
			calls++
			return 0, refused
		}, func(error) {})
		if !errors.Is(err, refused) || calls < 2 || time.Since(start) > time.Second {
			t.Errorf("err=%v calls=%d after %v", err, calls, time.Since(start))
		}
	})

	t.Run("each try is bounded", func(t *testing.T) {
		calls := 0
		_, err := waitReachable(context.Background(), 100*ms, ms, 10*ms, func(ctx context.Context) (int, error) {
			calls++
			<-ctx.Done()
			return 0, ctx.Err()
		}, func(error) {})
		if !errors.Is(err, context.DeadlineExceeded) || calls < 2 {
			t.Errorf("err=%v calls=%d", err, calls)
		}
	})

	t.Run("canceled", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		calls := 0
		_, err := waitReachable(ctx, time.Second, ms, time.Second, func(ctx context.Context) (int, error) {
			calls++
			return 0, refused
		}, func(error) {})
		if err == nil || calls != 1 {
			t.Errorf("err=%v calls=%d", err, calls)
		}
	})
}
