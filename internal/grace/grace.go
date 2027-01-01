// Package grace runs work that must finish although its caller left, such as
// recording a paid run. It also ends all of that work in time when the process
// has to exit.
package grace

import (
	"context"
	"sync"
	"time"
)

const (
	// recordTime is how long writing down an outcome may take.
	recordTime = 10 * time.Second
	// LastWords is how long it may take once the group has ended.
	LastWords = 2 * time.Second
)

// Group is a set of such work. A nil Group never ends.
type Group struct {
	ended context.Context
	end   context.CancelFunc
	mu    sync.Mutex
	open  int
}

// New returns a Group.
func New() *Group {
	g := &Group{}
	g.ended, g.end = context.WithCancel(context.Background())
	return g
}

// Detach returns a context that outlives its parent, for at most d and not
// past the end of the group. The work lasts until cancel is called.
func (g *Group) Detach(ctx context.Context, d time.Duration) (context.Context, context.CancelFunc) {
	return g.detach(ctx, d, 0)
}

// Record is Detach for writing down what happened. It still has LastWords
// after the group has ended.
func (g *Group) Record(ctx context.Context) (context.Context, context.CancelFunc) {
	return g.detach(ctx, recordTime, LastWords)
}

func (g *Group) detach(ctx context.Context, d, late time.Duration) (context.Context, context.CancelFunc) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), d)
	if g == nil {
		return ctx, cancel
	}
	g.add(1)
	unhook := context.AfterFunc(g.ended, func() {
		if late == 0 {
			cancel()
			return
		}
		t := time.AfterFunc(late, cancel)
		context.AfterFunc(ctx, func() { t.Stop() })
	})
	return ctx, sync.OnceFunc(func() {
		unhook()
		cancel()
		g.add(-1)
	})
}

func (g *Group) add(n int) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.open += n
}

// Do runs f to its end, but returns early when ctx ends.
func (g *Group) Do(ctx context.Context, d time.Duration, f func(context.Context) error) error {
	detached, cancel := g.Detach(ctx, d)
	done := make(chan error, 1)
	go func() {
		defer cancel()
		done <- f(detached)
	}()
	select {
	case err := <-done:
		return err
	case <-ctx.Done():
		return ctx.Err()
	}
}

// End cancels what still runs.
func (g *Group) End() { g.end() }

// Wait returns true once nothing is open, or false when ctx ends first.
func (g *Group) Wait(ctx context.Context) bool {
	for {
		g.mu.Lock()
		idle := g.open == 0
		g.mu.Unlock()
		if idle {
			return true
		}
		select {
		case <-ctx.Done():
			return false
		case <-time.After(5 * time.Millisecond):
		}
	}
}
