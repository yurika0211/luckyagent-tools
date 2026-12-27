package tool

import (
	"context"
	"net/http"
)

// CredentialProvider grants access for one call; the host owns storage and cleanup.
type CredentialProvider interface {
	WithCredential(context.Context, string, func([]byte) error) error
}

// HTTPOnlyProvider may constrain a credential to an approved request.
// The host may replace the transport before the callback runs.
type HTTPOnlyProvider interface {
	WithHTTP(context.Context, string, *http.Request, *http.Client, string, string, func([]byte) error) error
}

// RecipeFinder is an optional host adapter. The approved factory call can
// discover a recipe but never registers a wrapper in the same operation.
type RecipeFinder interface {
	FindRecipe(ctx context.Context, session, query, scope string) (string, error)
}
