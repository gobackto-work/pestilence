package store

import (
	"context"
	"errors"
	"fmt"
	"os"
	"slices"
	"testing"

	"github.com/gobackto-work/pestilence/internal/workspace"
)

const (
	ownerA   = "11111111-1111-4111-8111-111111111111"
	ownerB   = "22222222-2222-4222-8222-222222222222"
	tenantA  = "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa"
	tenantB  = "bbbbbbbb-bbbb-4bbb-8bbb-bbbbbbbbbbbb"
	revokeID = "cccccccc-cccc-4ccc-8ccc-cccccccccccc"
)

func revocationTestStore(t *testing.T) (*SQL, string) {
	t.Helper()
	if os.Getenv("PESTILENCE_TEST_POSTGRES_URL") == "" {
		t.Skip("requires a local test database")
	}
	return newStore(t)
}

func attributedRecord(t *testing.T, id, slug, tenantID, ownerID string) workspace.Workspace {
	t.Helper()
	w := record(t, id, slug)
	w.TenantID, w.OwnerID = tenantID, ownerID
	return w
}

func TestRevokeOrdersScopeFenceAndStopIntent(t *testing.T) {
	for _, tc := range []struct {
		rev  Revocation
		want []string
	}{
		{Revocation{ID: revokeID, Scope: ScopeMembership, TenantID: tenantA, OwnerID: ownerA}, []string{"aa"}},
		{Revocation{ID: revokeID, Scope: ScopeOwner, OwnerID: ownerA}, []string{"aa", "ba"}},
		{Revocation{ID: revokeID, Scope: ScopeTenant, TenantID: tenantA}, []string{"aa", "ab"}},
	} {
		t.Run(tc.rev.Scope, func(t *testing.T) {
			ctx := context.Background()
			s, dsn := revocationTestStore(t)
			all := []workspace.Workspace{
				attributedRecord(t, "aa", "gentle-otter-aaaa", tenantA, ownerA),
				attributedRecord(t, "ab", "gentle-otter-bbbb", tenantA, ownerB),
				attributedRecord(t, "ba", "gentle-otter-cccc", tenantB, ownerA),
				attributedRecord(t, "bb", "gentle-otter-dddd", tenantB, ownerB),
				attributedRecord(t, "legacy", "gentle-otter-eeee", "", "github#123"),
				attributedRecord(t, "legacy-uuid", "gentle-otter-ffff", "", ownerA),
			}
			for _, w := range all {
				if err := s.Create(ctx, w); err != nil {
					t.Fatal(err)
				}
			}
			if err := s.Revoke(ctx, tc.rev); err != nil {
				t.Fatal(err)
			}
			if err := s.Close(); err != nil {
				t.Fatal(err)
			}
			reopened, err := OpenPostgres(dsn)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = reopened.Close() }()
			if err := reopened.Revoke(ctx, tc.rev); err != nil {
				t.Fatalf("retry after restart: %v", err)
			}
			other := Revocation{ID: tc.rev.ID, Scope: ScopeTenant, TenantID: tenantB}
			if err := reopened.Revoke(ctx, other); !errors.Is(err, ErrRevocationConflict) {
				t.Fatalf("changed target for the same operation: %v", err)
			}
			op, refs, err := reopened.GetRevocation(ctx, tc.rev.ID)
			var ids []string
			for _, ref := range refs {
				ids = append(ids, ref.ID)
			}
			if err != nil || op != tc.rev || !slices.Equal(ids, tc.want) {
				t.Fatalf("stored operation = %+v, workspaces = %v, err = %v", op, ids, err)
			}
			for i, w := range all {
				w.StopRequested = slices.Contains(tc.want, w.ID)
				got, err := reopened.Get(ctx, w.ID)
				if err != nil || got != w {
					t.Fatalf("workspace = %+v, want %+v, err = %v", got, w, err)
				}
				if w.StopRequested {
					if err := reopened.UpdateState(ctx, w.ID, w.State, workspace.StateRunning); !errors.Is(err, ErrConflict) {
						t.Fatalf("start %s after revocation: %v", w.ID, err)
					}
				}
				creation := attributedRecord(t, "new-"+w.ID, fmt.Sprintf("golden-vole-aa%02d", i), w.TenantID, w.OwnerID)
				if err := reopened.Create(ctx, creation); (w.StopRequested && !errors.Is(err, ErrScopeRevoked)) || (!w.StopRequested && err != nil) {
					t.Fatalf("create %s, want fenced=%t, err=%v", creation.ID, w.StopRequested, err)
				}
			}
		})
	}
}

func TestRevokeFencesAnEmptyScope(t *testing.T) {
	ctx := context.Background()
	s, _ := revocationTestStore(t)
	r := Revocation{ID: revokeID, Scope: ScopeMembership, TenantID: tenantA, OwnerID: ownerA}
	if err := s.Revoke(ctx, r); err != nil {
		t.Fatal(err)
	}
	if _, refs, err := s.GetRevocation(ctx, r.ID); err != nil || refs == nil || len(refs) != 0 {
		t.Fatalf("empty scope: refs = %v, err = %v", refs, err)
	}
	w := attributedRecord(t, "late", "gentle-otter-aaaa", tenantA, ownerA)
	if err := s.Create(ctx, w); !errors.Is(err, ErrScopeRevoked) {
		t.Fatalf("creation after empty revocation: %v", err)
	}
}

func TestRevokeRollsBackFenceWhenStopWriteFails(t *testing.T) {
	ctx := context.Background()
	s, _ := revocationTestStore(t)
	w := attributedRecord(t, "existing", "gentle-otter-aaaa", tenantA, ownerA)
	if err := s.Create(ctx, w); err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.ExecContext(ctx, `ALTER TABLE workspaces ADD CHECK (NOT stop_requested)`); err != nil {
		t.Fatal(err)
	}
	r := Revocation{ID: revokeID, Scope: ScopeTenant, TenantID: tenantA}
	if err := s.Revoke(ctx, r); err == nil {
		t.Fatal("failed stop write was reported as accepted")
	}
	if _, _, err := s.GetRevocation(ctx, r.ID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("partially committed operation: %v", err)
	}
	if err := s.Create(ctx, attributedRecord(t, "next", "gentle-otter-bbbb", tenantA, ownerB)); err != nil {
		t.Fatalf("failed stop committed the fence: %v", err)
	}
}

func TestRevokeRacesWithCreateAcrossConnections(t *testing.T) {
	ctx := context.Background()
	s, dsn := revocationTestStore(t)
	writer, err := OpenPostgres(dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = writer.Close() }()
	for _, scope := range []string{ScopeMembership, ScopeOwner, ScopeTenant} {
		for i := range 12 {
			key := fmt.Sprintf("%08x", i)
			w := attributedRecord(t, scope+key, fmt.Sprintf("%s-otter-%04x", scope, i),
				key+"-aaaa-4aaa-8aaa-aaaaaaaaaaaa", key+"-bbbb-4bbb-8bbb-bbbbbbbbbbbb")
			// Each scope already fenced its previous matches; use distinct IDs here.
			r := Revocation{ID: key + "-cccc-4ccc-8ccc-cccccccccccc", Scope: scope, TenantID: w.TenantID, OwnerID: w.OwnerID}
			switch scope {
			case ScopeOwner:
				w.OwnerID = key + "-dddd-4ddd-8ddd-dddddddddddd"
				r.ID, r.TenantID, r.OwnerID = key+"-dddd-4ddd-8ddd-dddddddddddd", "", w.OwnerID
			case ScopeTenant:
				w.TenantID = key + "-eeee-4eee-8eee-eeeeeeeeeeee"
				r.ID, r.TenantID, r.OwnerID = key+"-eeee-4eee-8eee-eeeeeeeeeeee", w.TenantID, ""
			}
			created := make(chan error, 1)
			start := make(chan struct{})
			go func() {
				<-start
				created <- writer.Create(ctx, w)
			}()
			close(start)
			revocationErr := s.Revoke(ctx, r)
			createErr := <-created
			if revocationErr != nil {
				t.Fatal(revocationErr)
			}
			got, getErr := s.Get(ctx, w.ID)
			switch {
			case createErr == nil && getErr == nil && got.StopRequested:
			case errors.Is(createErr, ErrScopeRevoked) && errors.Is(getErr, ErrNotFound):
			default:
				t.Fatalf("unfenced creation: scope=%s create=%v get=%v workspace=%+v", scope, createErr, getErr, got)
			}
		}
	}
}
