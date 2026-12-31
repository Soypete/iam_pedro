package pedro

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/url"
	"strings"

	"github.com/haikeilabs/agentware/go/llm"
)

// backendTagger wraps a backend and tags its transport and status errors
// with ErrBackendUnavailable, so callers can tell an outage
// (infrastructure) from a model output failure.
type backendTagger struct {
	inner llm.Backend
}

func (b backendTagger) Complete(ctx context.Context, req *llm.Request) (*llm.Response, error) {
	resp, err := b.inner.Complete(ctx, req)
	if err == nil {
		return resp, nil
	}
	if isBackendUnavailable(err) {
		return nil, fmt.Errorf("%w: %w", ErrBackendUnavailable, err)
	}
	return nil, err
}

func (b backendTagger) SupportsNativeToolCalling() bool { return b.inner.SupportsNativeToolCalling() }
func (b backendTagger) ModelName() string               { return b.inner.ModelName() }
func (b backendTagger) ContextWindowSize() int          { return b.inner.ContextWindowSize() }

// isBackendUnavailable reports whether err is a transport or status
// failure from the model backend: a *url.Error or net.Error (the SDK
// wraps those as "request failed: %w") or an unwrapped
// "server returned status ..." error. Everything else (e.g. a response
// the SDK could not decode) is left for the caller to classify.
func isBackendUnavailable(err error) bool {
	var urlErr *url.Error
	if errors.As(err, &urlErr) {
		return true
	}
	var netErr net.Error
	if errors.As(err, &netErr) {
		return true
	}
	return strings.HasPrefix(err.Error(), "server returned status")
}
