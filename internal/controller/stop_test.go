package controller

import (
	"context"
	"errors"
	"testing"

	"github.com/gobackto-work/pestilence/internal/store"
	"github.com/gobackto-work/pestilence/internal/tenant"
	"github.com/gobackto-work/pestilence/internal/workspace"
)

// stopTestStore can return an outdated List result while Get sees committed intent.
type stopTestStore struct {
	store.Store
	current workspace.Workspace
	stale   bool
}

func (s *stopTestStore) List(context.Context) ([]workspace.Workspace, error) {
	w := s.current
	if s.stale {
		w.StopRequested = false
	}
	return []workspace.Workspace{w}, nil
}

func (s *stopTestStore) Get(context.Context, string) (workspace.Workspace, error) {
	return s.current, nil
}

func stopTestWorkspace(state workspace.State) workspace.Workspace {
	return workspace.Workspace{
		ID: "example", Slug: "fuzzy-wombat-x7q3", State: state,
		Limits: workspace.Limits{CPU: "1", Memory: "2Gi", Storage: "10Gi", MaxPods: 4},
	}
}

func TestStopIntentDiscardsStaleStartAndDriftCandidates(t *testing.T) {
	for _, state := range []workspace.State{workspace.StateProvisioning, workspace.StateRunning} {
		t.Run(string(state), func(t *testing.T) {
			ctx := context.Background()
			s := &stopTestStore{current: stopTestWorkspace(state), stale: true}
			s.current.StopRequested = true
			p := &fakeProvisioner{}
			c := New(s, p, Config{}, 0, nil)
			if err := c.ReconcileOnce(ctx); err != nil {
				t.Fatal(err)
			}
			if err := c.DriftSweep(ctx); err != nil {
				t.Fatal(err)
			}
			if len(p.ensured) != 0 {
				t.Fatalf("started a workspace with committed stop intent: %v", p.ensured)
			}
		})
	}
}

func TestStopIntentRetriesComputeOnlyAfterRestart(t *testing.T) {
	ctx := context.Background()
	s := &stopTestStore{current: stopTestWorkspace(workspace.StateFailed)}
	s.current.StopRequested = true
	before := s.current
	failure := errors.New("temporary stop error")
	p := &fakeProvisioner{stopErr: failure}
	if err := New(s, p, Config{}, 0, nil).ReconcileOnce(ctx); !errors.Is(err, failure) {
		t.Fatalf("first stop: got %v, want %v", err, failure)
	}
	p.stopErr = nil
	c := New(s, p, Config{}, 0, nil)
	if err := c.ReconcileOnce(ctx); err != nil {
		t.Fatal(err)
	}
	if len(p.stopped) != 2 || p.stopped[1].Slug != before.Slug || len(p.ensured) != 0 || len(p.deleted) != 0 || s.current != before {
		t.Fatalf("stop changed lifecycle or failed to retry: calls=%+v record=%+v", p, s.current)
	}
}

type inFlightStartStore struct{ stopTestStore }

func (s *inFlightStartStore) SetError(context.Context, string, string) error { return nil }

func (s *inFlightStartStore) UpdateState(_ context.Context, _ string, _, to workspace.State) error {
	if s.current.StopRequested && to == workspace.StateRunning {
		return store.ErrConflict
	}
	s.current.State = to
	return nil
}

type inFlightProvisioner struct {
	fakeProvisioner
	recordStop func()
}

func (p *inFlightProvisioner) Ensure(ctx context.Context, spec tenant.Spec) error {
	p.recordStop()
	return p.fakeProvisioner.Ensure(ctx, spec)
}

func TestStopArrivesDuringEnsure(t *testing.T) {
	ctx := context.Background()
	s := &inFlightStartStore{stopTestStore{current: stopTestWorkspace(workspace.StateProvisioning)}}
	p := &inFlightProvisioner{recordStop: func() { s.current.StopRequested = true }}
	c := New(s, p, Config{}, 0, nil)
	if err := c.ReconcileOnce(ctx); err != nil {
		t.Fatal(err)
	}
	if s.current.State == workspace.StateRunning || len(p.ensured) != 1 {
		t.Fatal("in-flight start did not run or published RUNNING after stop intent")
	}
	if err := c.ReconcileOnce(ctx); err != nil {
		t.Fatal(err)
	}
	if len(p.ensured) != 1 || len(p.stopped) != 1 {
		t.Fatalf("expected one in-flight start and one stop, got %+v", p.fakeProvisioner)
	}
}
