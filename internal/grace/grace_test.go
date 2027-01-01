package grace

import (
	"context"
	"errors"
	"testing"
	"time"
)

func within(t *testing.T, d time.Duration) context.Context {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), d)
	t.Cleanup(cancel)
	return ctx
}

func TestWorkOutlivesItsCaller(t *testing.T) {
	g := New()
	caller, leave := context.WithCancel(t.Context())
	release, finished := make(chan struct{}), make(chan error, 1)
	returned := make(chan error, 1)
	go func() {
		returned <- g.Do(caller, time.Minute, func(ctx context.Context) error {
			<-release
			finished <- ctx.Err()
			return nil
		})
	}()
	for g.Wait(within(t, 0)) {
		time.Sleep(time.Millisecond)
	}
	leave()
	if err := <-returned; !errors.Is(err, context.Canceled) {
		t.Errorf("%v", err)
	}
	if g.Wait(within(t, 20*time.Millisecond)) {
		t.Error("the work is not counted")
	}
	close(release)
	if err := <-finished; err != nil {
		t.Errorf("the work was cut: %v", err)
	}
	if !g.Wait(within(t, time.Second)) {
		t.Error("finished work is still counted")
	}
}

func TestEnd(t *testing.T) {
	g := New()
	work, done := g.Detach(t.Context(), time.Minute)
	record, recorded := g.Record(t.Context())
	g.End()
	select {
	case <-work.Done():
	case <-time.After(time.Second):
		t.Fatal("the work goes on")
	}
	late, alsoRecorded := g.Record(t.Context())
	if record.Err() != nil || late.Err() != nil {
		t.Error("no time to record the outcome")
	}
	if ctx, cancel := g.Detach(t.Context(), time.Minute); ctx.Err() == nil {
		<-ctx.Done()
		cancel()
	} else {
		cancel()
	}
	for _, ctx := range []context.Context{record, late} {
		select {
		case <-ctx.Done():
		case <-time.After(LastWords + time.Second):
			t.Fatal("recording never ends")
		}
	}
	done()
	done() // twice counts once
	recorded()
	alsoRecorded()
	if !g.Wait(within(t, time.Second)) {
		t.Error("still open")
	}
}

func TestNilGroup(t *testing.T) {
	var g *Group
	if err := g.Do(t.Context(), time.Second, func(ctx context.Context) error { return ctx.Err() }); err != nil {
		t.Error(err)
	}
}
