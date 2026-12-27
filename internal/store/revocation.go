package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"

	"github.com/gobackto-work/pestilence/internal/workspace"
)

const (
	// ScopeMembership fences one owner within one tenant.
	ScopeMembership = "membership"
	// ScopeOwner fences one owner across tenants.
	ScopeOwner = "owner"
	// ScopeTenant fences all owners within one tenant.
	ScopeTenant = "tenant"
)

// Revocation binds a Town operation ID to a permanent workspace creation fence.
type Revocation struct {
	ID       string `json:"id"`
	Scope    string `json:"scope"`
	TenantID string `json:"tenantId,omitempty"`
	OwnerID  string `json:"ownerId,omitempty"`
}

// Validate checks the operation ID and the identifiers required for its scope.
func (r Revocation) Validate() error {
	if !workspace.ValidTownID(r.ID) {
		return errors.New("id must be a canonical non-zero UUID")
	}
	switch r.Scope {
	case ScopeMembership:
		if workspace.ValidTownID(r.TenantID) && workspace.ValidTownID(r.OwnerID) {
			return nil
		}
		return errors.New("membership scope requires UUID tenantId and ownerId")
	case ScopeOwner:
		if r.TenantID == "" && workspace.ValidTownID(r.OwnerID) {
			return nil
		}
		return errors.New("owner scope requires UUID ownerId and no tenantId")
	case ScopeTenant:
		if workspace.ValidTownID(r.TenantID) && r.OwnerID == "" {
			return nil
		}
		return errors.New("tenant scope requires UUID tenantId and no ownerId")
	default:
		return errors.New("scope must be membership, owner or tenant")
	}
}

// WorkspaceRef identifies a workspace affected by committed revocation intent.
type WorkspaceRef struct {
	ID   string `json:"id"`
	Slug string `json:"slug"`
}

const createRevocations = `
CREATE TABLE IF NOT EXISTS workspace_revocations (
    id        TEXT PRIMARY KEY,
    scope     TEXT NOT NULL,
    tenant_id TEXT NOT NULL,
    owner_id  TEXT NOT NULL,
    CHECK ((scope = 'membership' AND tenant_id <> '' AND owner_id <> '') OR
           (scope = 'tenant' AND tenant_id <> '' AND owner_id = '') OR
           (scope = 'owner' AND tenant_id = '' AND owner_id <> ''))
)`

const revocationMatches = `w.tenant_id IS NOT NULL AND
    ((r.scope = 'membership' AND r.tenant_id = w.tenant_id AND r.owner_id = w.owner_id) OR
     (r.scope = 'tenant' AND r.tenant_id = w.tenant_id) OR
     (r.scope = 'owner' AND r.owner_id = w.owner_id))`

// Revoke orders against other revocations and attributed Create calls. A
// concurrent create either commits first and receives stop intent, or sees the
// committed fence and cannot insert. The lock also covers initially empty scopes.
func (s *SQL) Revoke(ctx context.Context, r Revocation) error {
	if err := r.Validate(); err != nil {
		return err
	}
	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted})
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	if _, err := tx.ExecContext(ctx, `LOCK TABLE workspace_revocations IN SHARE ROW EXCLUSIVE MODE`); err != nil {
		return fmt.Errorf("lock workspace revocations: %w", err)
	}
	stored, err := scanRevocation(tx.QueryRowContext(ctx, selectRevocation, r.ID))
	switch {
	case err == nil:
		if stored != r {
			return ErrRevocationConflict
		}
		return tx.Commit()
	case !errors.Is(err, sql.ErrNoRows):
		return fmt.Errorf("read workspace revocation: %w", err)
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO workspace_revocations (id, scope, tenant_id, owner_id) VALUES ($1, $2, $3, $4)`,
		r.ID, r.Scope, r.TenantID, r.OwnerID); err != nil {
		return fmt.Errorf("insert workspace revocation: %w", err)
	}
	if _, err := tx.ExecContext(ctx, `UPDATE workspaces AS w SET stop_requested = TRUE
		FROM workspace_revocations AS r WHERE r.id = $1 AND NOT w.stop_requested AND `+revocationMatches, r.ID); err != nil {
		return fmt.Errorf("stop revoked workspace scope: %w", err)
	}
	return tx.Commit()
}

const selectRevocation = `SELECT id, scope, tenant_id, owner_id FROM workspace_revocations WHERE id = $1`

func scanRevocation(row rowScanner) (Revocation, error) {
	var r Revocation
	err := row.Scan(&r.ID, &r.Scope, &r.TenantID, &r.OwnerID)
	return r, err
}

// GetRevocation returns committed intent and its stable workspace references.
func (s *SQL) GetRevocation(ctx context.Context, id string) (Revocation, []WorkspaceRef, error) {
	r, err := scanRevocation(s.db.QueryRowContext(ctx, selectRevocation, id))
	if errors.Is(err, sql.ErrNoRows) {
		return Revocation{}, nil, ErrNotFound
	}
	if err != nil {
		return Revocation{}, nil, fmt.Errorf("read workspace revocation: %w", err)
	}
	// Matching records are immutable tombstones, and the fence excludes new matches.
	rows, err := s.db.QueryContext(ctx, `SELECT w.id, w.slug FROM workspaces AS w
		JOIN workspace_revocations AS r ON `+revocationMatches+` WHERE r.id = $1 ORDER BY w.id`, id)
	if err != nil {
		return Revocation{}, nil, fmt.Errorf("list revoked workspaces: %w", err)
	}
	defer func() { _ = rows.Close() }()
	refs := make([]WorkspaceRef, 0)
	for rows.Next() {
		var ref WorkspaceRef
		if err := rows.Scan(&ref.ID, &ref.Slug); err != nil {
			return Revocation{}, nil, err
		}
		refs = append(refs, ref)
	}
	return r, refs, rows.Err()
}
