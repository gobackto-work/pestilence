package store

import (
	"context"
	"errors"
	"testing"

	"github.com/gobackto-work/pestilence/internal/testutil"
	"github.com/gobackto-work/pestilence/internal/workspace"
)

func TestStopIntentPersistsAndBlocksStart(t *testing.T) {
	dsn := testutil.PostgresSchema(t)
	open := func() (*SQL, error) { return OpenPostgres(dsn) }
	s, err := open()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	checkStopIntent(t, s, open)
}

func checkStopIntent(t *testing.T, s *SQL, reopen func() (*SQL, error)) {
	t.Helper()
	ctx := context.Background()
	failed := record(t, "failed", "fuzzy-wombat-x7q3")
	failed.State = workspace.StateFailed
	queued := record(t, "queued", "gentle-otter-a8b4")
	for _, w := range []workspace.Workspace{failed, queued} {
		if err := s.Create(ctx, w); err != nil {
			t.Fatal(err)
		}
		for range 2 {
			if err := s.RequestStop(ctx, w.ID); err != nil {
				t.Fatal(err)
			}
		}
	}
	if err := s.RequestStop(ctx, "unknown"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("stop unknown workspace: %v", err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	s, err := reopen()
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = s.Close() }()
	for _, w := range []workspace.Workspace{failed, queued} {
		got, err := s.Get(ctx, w.ID)
		w.StopRequested = true
		if err != nil || got != w {
			t.Fatalf("want retained record %+v, got %+v (%v)", w, got, err)
		}
	}
	if err := s.UpdateState(ctx, failed.ID, failed.State, workspace.StateProvisioning); !errors.Is(err, ErrConflict) {
		t.Fatalf("retry after stop: %v", err)
	}
	if err := s.UpdateState(ctx, queued.ID, queued.State, workspace.StateRunning); !errors.Is(err, ErrConflict) {
		t.Fatalf("in-flight start after stop: %v", err)
	}
	if err := s.UpdateState(ctx, queued.ID, queued.State, workspace.StateDeleting); err != nil {
		t.Fatalf("stop must not block an explicit purge: %v", err)
	}
}
