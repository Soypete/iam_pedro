package pedro

import (
	"context"
	"fmt"

	"github.com/haikeilabs/agentware/go/llm"
)

// backendTagger wraps a backend and tags its errors with
// ErrBackendUnavailable, so callers can tell an outage (infrastructure)
// from a model output failure.
type backendTagger struct {
	inner llm.Backend
}

func (b backendTagger) Complete(ctx context.Context, req *llm.Request) (*llm.Response, error) {
	resp, err := b.inner.Complete(ctx, req)
	if err != nil {
		return nil, fmt.Errorf("%w: %w", ErrBackendUnavailable, err)
	}
	return resp, nil
}

func (b backendTagger) SupportsNativeToolCalling() bool { return b.inner.SupportsNativeToolCalling() }
func (b backendTagger) ModelName() string               { return b.inner.ModelName() }
func (b backendTagger) ContextWindowSize() int          { return b.inner.ContextWindowSize() }
