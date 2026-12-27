package auth

import (
	"crypto/ed25519"
	"errors"
	"time"

	"github.com/gobackto-work/pestilence/internal/workspace"
	"github.com/golang-jwt/jwt/v5"
)

const (
	// RevocationAudience is reserved for the service API.
	RevocationAudience = "pestilence-revocation"
	// RevocationSubject identifies Town's revocation service.
	RevocationSubject   = "town-revoker"
	maxTownAssertionTTL = 120 * time.Second
)

// WorkspacePrincipal is the owner and selected tenant asserted by Town.
// Legacy assertions have an empty TenantID.
type WorkspacePrincipal struct {
	OwnerID  string
	TenantID string
}

// VerifyTownWorkspace verifies a user assertion for one Town account and tenant.
func (v *Verifier) VerifyTownWorkspace(assertion string) (WorkspacePrincipal, error) {
	var claims struct {
		jwt.RegisteredClaims
		TenantID string `json:"tenant_id"`
	}
	if err := v.verifyClaims(assertion, &claims); err != nil {
		return WorkspacePrincipal{}, err
	}
	if !validTownAssertionLifetime(claims.RegisteredClaims) || !workspace.ValidTownID(claims.Subject) || !workspace.ValidTownID(claims.TenantID) {
		return WorkspacePrincipal{}, ErrUnauthorized
	}
	return WorkspacePrincipal{OwnerID: claims.Subject, TenantID: claims.TenantID}, nil
}

// RevocationVerifier accepts only Town's dedicated service signer and identity.
type RevocationVerifier struct{ verifier *Verifier }

// NewRevocationVerifier refuses to reuse the ordinary user signer or audience.
func NewRevocationVerifier(key ed25519.PublicKey, userVerifier *Verifier) (*RevocationVerifier, error) {
	if userVerifier == nil || key.Equal(userVerifier.key) || userVerifier.audience == RevocationAudience {
		return nil, errors.New("revocation requires a distinct signer and audience from user assertions")
	}
	v, err := NewVerifier(key, Issuer, RevocationAudience, 0)
	if err != nil {
		return nil, err
	}
	return &RevocationVerifier{verifier: v}, nil
}

// Verify checks a service assertion without granting any user identity.
func (v *RevocationVerifier) Verify(assertion string) error {
	var claims jwt.RegisteredClaims
	if err := v.verifier.verifyClaims(assertion, &claims); err != nil {
		return err
	}
	if claims.Subject != RevocationSubject || len(claims.Audience) != 1 || !validTownAssertionLifetime(claims) {
		return ErrUnauthorized
	}
	return nil
}

func validTownAssertionLifetime(claims jwt.RegisteredClaims) bool {
	if claims.IssuedAt == nil || claims.ExpiresAt == nil {
		return false
	}
	ttl := claims.ExpiresAt.Sub(claims.IssuedAt.Time)
	return ttl > 0 && ttl <= maxTownAssertionTTL
}
