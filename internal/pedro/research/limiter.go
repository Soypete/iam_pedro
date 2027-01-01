package research

import (
	"context"
	"fmt"
)

// Model slot defaults: pedrogpt serves two requests at once, and one of them
// is kept for chat replies.
const (
	DefaultModelSlots    = 2
	DefaultReservedSlots = 1
)

// ModelLimiter caps how many model calls subagents make at the same time, so
// that some of the model server's slots stay free for chat replies. Share one
// limiter between everything that is not a chat reply. Chat replies do not
// take a slot from it and so never wait.
type ModelLimiter struct {
	slots chan struct{}
}

// NewModelLimiter builds a limiter for a server with total slots, of which
// reserved are kept for chat. Zero means the default. At least one slot must
// be left for subagents.
func NewModelLimiter(total, reserved int) (*ModelLimiter, error) {
	if total == 0 {
		total = DefaultModelSlots
	}
	if reserved == 0 {
		reserved = DefaultReservedSlots
	}
	if reserved < 1 || reserved >= total {
		return nil, fmt.Errorf("research: cannot reserve %d of %d model slots: keep at least one for chat and one for subagents", reserved, total)
	}
	return &ModelLimiter{slots: make(chan struct{}, total-reserved)}, nil
}

// Do runs fn while holding a slot. It returns ctx's error, without running
// fn, when ctx ends first.
func (l *ModelLimiter) Do(ctx context.Context, fn func(context.Context) error) error {
	select {
	case l.slots <- struct{}{}:
	case <-ctx.Done():
		return ctx.Err()
	}
	defer func() { <-l.slots }()
	if err := ctx.Err(); err != nil {
		return err // both were ready and select picked the slot
	}
	return fn(ctx)
}
