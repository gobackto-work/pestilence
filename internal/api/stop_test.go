package api

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/gobackto-work/pestilence/internal/auth"
	"github.com/gobackto-work/pestilence/internal/store"
	"github.com/gobackto-work/pestilence/internal/workspace"
)

type retryStopStore struct {
	store.Store
	requested bool
	updates   int
}

func (s *retryStopStore) Get(context.Context, string) (workspace.Workspace, error) {
	return workspace.Workspace{ID: "workspace-1", OwnerID: testOwner, State: workspace.StateFailed, StopRequested: s.requested}, nil
}

func (s *retryStopStore) UpdateState(context.Context, string, workspace.State, workspace.State) error {
	s.updates++
	return store.ErrConflict
}

func TestStopIntentRejectsRetry(t *testing.T) {
	for _, tc := range []struct {
		name      string
		requested bool
		updates   int
	}{
		{name: "already recorded", requested: true},
		{name: "races with transition", updates: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := &retryStopStore{requested: tc.requested}
			srv := &Server{store: s}
			r := httptest.NewRequest(http.MethodPost, "/api/workspaces/workspace-1/retry", nil)
			r.SetPathValue("id", "workspace-1")
			r = r.WithContext(context.WithValue(r.Context(), principalKey{}, auth.WorkspacePrincipal{OwnerID: testOwner}))
			w := httptest.NewRecorder()
			srv.handleRetry(w, r)
			if w.Code != http.StatusConflict || s.updates != tc.updates {
				t.Fatalf("retry returned %d with %d transition attempts", w.Code, s.updates)
			}
		})
	}
}
