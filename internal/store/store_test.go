package store_test

import (
	"context"
	"errors"
	"sync"
	"testing"
	"testing/fstest"

	"github.com/hackclub/apify-proxy/internal/store"
	"github.com/hackclub/apify-proxy/internal/testdb"
)

func open(t *testing.T) *store.Store {
	t.Helper()
	s, err := store.Open(context.Background(), testdb.URL(t))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(s.Close)
	return s
}

func TestMigrateRunsOnlyUpFilesInOrder(t *testing.T) {
	s, ctx := open(t), context.Background()
	files := fstest.MapFS{
		"0002_b.up.sql":   {Data: []byte("INSERT INTO a VALUES (2)")},
		"0001_a.up.sql":   {Data: []byte("CREATE TABLE a (n int)")},
		"0001_a.down.sql": {Data: []byte("DROP TABLE a")},
		"notes.sql":       {Data: []byte("SELECT broken")},
	}
	applied, err := s.MigrateFS(ctx, files)
	if err != nil {
		t.Fatal(err)
	}
	if len(applied) != 2 || applied[0] != "0001_a" || applied[1] != "0002_b" {
		t.Fatalf("applied = %v", applied)
	}
	var n int
	if err := s.Pool.QueryRow(ctx, "SELECT n FROM a").Scan(&n); err != nil || n != 2 {
		t.Fatalf("n=%d err=%v", n, err)
	}
	if again, err := s.MigrateFS(ctx, files); err != nil || len(again) != 0 {
		t.Fatalf("second run applied %v, err %v", again, err)
	}
}

func TestMigrateRollsBackAFailedFile(t *testing.T) {
	s, ctx := open(t), context.Background()
	files := fstest.MapFS{"0001_a.up.sql": {Data: []byte("CREATE TABLE a (n int); SELECT nope")}}
	if _, err := s.MigrateFS(ctx, files); err == nil {
		t.Fatal("want an error")
	}
	files["0001_a.up.sql"] = &fstest.MapFile{Data: []byte("CREATE TABLE a (n int)")}
	if _, err := s.MigrateFS(ctx, files); err != nil {
		t.Fatalf("half-applied migration left behind: %v", err)
	}
}

func TestMigrateRejectsAnEditedFile(t *testing.T) {
	s, ctx := open(t), context.Background()
	files := fstest.MapFS{"0001_a.up.sql": {Data: []byte("CREATE TABLE a (n int)")}}
	if _, err := s.MigrateFS(ctx, files); err != nil {
		t.Fatal(err)
	}
	files["0001_a.up.sql"] = &fstest.MapFile{Data: []byte("CREATE TABLE a (n bigint)")}
	if _, err := s.MigrateFS(ctx, files); err == nil {
		t.Fatal("an edited migration was accepted")
	}
}

func TestMigrateConcurrently(t *testing.T) {
	s := open(t)
	var wg sync.WaitGroup
	for range 4 {
		wg.Go(func() {
			if _, err := s.Migrate(context.Background()); err != nil {
				t.Error(err)
			}
		})
	}
	wg.Wait()
}

func TestAccounts(t *testing.T) {
	s, ctx := testdb.New(t), context.Background()
	a, err := s.CreateAccount(ctx, store.NewAccount{Name: "Example Robotics", HCBOrgID: "org_child1", SpendLimitMicros: 10_000_000})
	if err != nil {
		t.Fatal(err)
	}
	if a.Status != store.AccountActive {
		t.Errorf("status = %s", a.Status)
	}
	if _, err := s.CreateAccount(ctx, store.NewAccount{Name: "Example Robotics", SpendLimitMicros: 1}); !errors.Is(err, store.ErrConflict) {
		t.Errorf("duplicate name: %v", err)
	}
	if _, err := s.CreateAccount(ctx, store.NewAccount{Name: "Negative", SpendLimitMicros: -1}); err == nil {
		t.Error("negative limit accepted")
	}
	if err := s.SuspendAccount(ctx, a.ID, "manual"); err != nil {
		t.Fatal(err)
	}
	got, err := s.Account(ctx, a.ID)
	if err != nil || got.Status != store.AccountSuspended || got.SuspendedReason != "manual" {
		t.Errorf("%+v %v", got, err)
	}
	if err := s.ResumeAccount(ctx, a.ID); err != nil {
		t.Fatal(err)
	}
	if got, err := s.Account(ctx, a.ID); err != nil || got.Status != store.AccountActive || got.SuspendedReason != "" {
		t.Errorf("%+v", got)
	}
	if _, err := s.Account(ctx, "00000000-0000-0000-0000-000000000000"); !errors.Is(err, store.ErrNotFound) {
		t.Errorf("missing account: %v", err)
	}
	if _, err := s.Account(ctx, "not-a-uuid"); !errors.Is(err, store.ErrNotFound) {
		t.Errorf("malformed id: %v", err)
	}
}
