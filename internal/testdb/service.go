// Test stand-ins for other backend services: ServiceSigners makes a service token signer with a fresh key for each
// named service, serves their public keys and returns a verifier that trusts them all, the way AUTH_SERVICE_ISSUERS
// does in production. ServiceSigner does the same for one service.

package testdb

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"net/http/httptest"
	"testing"

	"github.com/EntrypointLabs/ultrafinance-kit/auth"
	"github.com/stretchr/testify/require"
)

// ServiceSigner returns a token signer for the named service and a verifier that trusts its keys.
func ServiceSigner(t *testing.T, service string) (*auth.Signer, *auth.Verifier) {
	t.Helper()
	signers, verifier := ServiceSigners(t, service)
	return signers[0], verifier
}

// ServiceSigners returns a token signer for each named service, in order, and one verifier that trusts them all.
func ServiceSigners(t *testing.T, services ...string) ([]*auth.Signer, *auth.Verifier) {
	t.Helper()
	signers := make([]*auth.Signer, 0, len(services))
	issuers := make([]auth.Issuer, 0, len(services))
	for _, service := range services {
		seed := make([]byte, ed25519.SeedSize)
		_, err := rand.Read(seed)
		require.NoError(t, err)
		signer, err := auth.NewSigner(service, base64.StdEncoding.EncodeToString(seed), "k1")
		require.NoError(t, err)
		keys := httptest.NewServer(signer.JWKSHandler())
		t.Cleanup(keys.Close)
		signers = append(signers, signer)
		issuers = append(issuers, auth.Issuer{Name: service, JWKSURL: keys.URL + auth.JWKSPath, Kind: auth.Service})
	}
	fetcher, err := auth.NewJWKSFetcher(issuers...)
	require.NoError(t, err)
	t.Cleanup(func() { _ = fetcher.Close() })
	require.NoError(t, fetcher.FetchOnStartup(context.Background()))
	return signers, auth.NewVerifier(fetcher)
}
