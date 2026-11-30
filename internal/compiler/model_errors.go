package compiler

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"

	"github.com/xoai/sage-wiki/internal/config"
)

// ErrModelErrorThreshold is returned when consecutive model (LLM or embedding)
// calls fail up to the configured ceiling.
var ErrModelErrorThreshold = errors.New("compiler: stopped after consecutive model errors")

// ModelErrorGuard tracks consecutive model invocation failures across passes
// and trips cancellation once the configured failure ceiling is reached.
type ModelErrorGuard struct {
	mu          sync.Mutex
	limit       int
	consecutive int
	tripped     bool
	lastErr     error
	cancel      context.CancelFunc
}

// NewModelErrorGuard builds a guard with the given consecutive error limit
// (defaulting to 3 when limit <= 0) and an optional cancellation callback.
func NewModelErrorGuard(limit int, cancel context.CancelFunc) *ModelErrorGuard {
	if limit <= 0 {
		limit = 3
	}
	return &ModelErrorGuard{
		limit:  limit,
		cancel: cancel,
	}
}

// SetCancel updates the cancellation callback associated with the guard.
func (g *ModelErrorGuard) SetCancel(cancel context.CancelFunc) {
	if g == nil {
		return
	}
	g.mu.Lock()
	g.cancel = cancel
	alreadyTripped := g.tripped
	g.mu.Unlock()
	if alreadyTripped && cancel != nil {
		cancel()
	}
}

// RecordSuccess resets the consecutive error counter.
func (g *ModelErrorGuard) RecordSuccess() {
	if g == nil {
		return
	}
	g.mu.Lock()
	g.consecutive = 0
	g.mu.Unlock()
}

// RecordError records a model call failure and trips the guard if the
// consecutive error threshold is reached. Context cancellations are ignored.
func (g *ModelErrorGuard) RecordError(err error) bool {
	if g == nil || err == nil || errors.Is(err, context.Canceled) {
		return false
	}
	g.mu.Lock()
	g.consecutive++
	g.lastErr = err
	justTripped := false
	var cancel context.CancelFunc
	if g.consecutive >= g.limit {
		if !g.tripped {
			justTripped = true
		}
		g.tripped = true
		cancel = g.cancel
	}
	tripped := g.tripped
	g.mu.Unlock()

	if justTripped && cancel != nil {
		cancel()
	}
	return tripped
}

// Tripped reports whether the consecutive error limit has been reached.
func (g *ModelErrorGuard) Tripped() bool {
	if g == nil {
		return false
	}
	g.mu.Lock()
	tripped := g.tripped
	g.mu.Unlock()
	return tripped
}

// Err returns ErrModelErrorThreshold wrapped with context if tripped, or nil.
func (g *ModelErrorGuard) Err() error {
	if g == nil {
		return nil
	}
	g.mu.Lock()
	tripped := g.tripped
	count := g.consecutive
	lastErr := g.lastErr
	g.mu.Unlock()
	if !tripped {
		return nil
	}
	return fmt.Errorf("%w (%d consecutive errors): %v", ErrModelErrorThreshold, count, lastErr)
}

type modelErrorGuardCtxKey struct{}

// WithModelErrorGuard attaches a ModelErrorGuard to ctx so optional passes
// (Pass 2b triples, Pass 4 entity resolution and community summaries) share
// the same consecutive-error circuit breaker without widening their signatures.
func WithModelErrorGuard(ctx context.Context, g *ModelErrorGuard) context.Context {
	if g == nil {
		return ctx
	}
	if ctx == nil {
		ctx = context.Background()
	}
	return context.WithValue(ctx, modelErrorGuardCtxKey{}, g)
}

func modelErrorGuardFromContext(ctx context.Context) *ModelErrorGuard {
	if ctx == nil {
		return nil
	}
	g, _ := ctx.Value(modelErrorGuardCtxKey{}).(*ModelErrorGuard)
	return g
}

// isIgnoredAutoEmbedError reports whether an embedding HTTP 400/404 should degrade
// gracefully because no dedicated embedding model was explicitly configured.
func isIgnoredAutoEmbedError(cfg *config.Config, err error) bool {
	if cfg == nil || (cfg.Embed != nil && cfg.Embed.Model != "") || err == nil {
		return false
	}
	msg := err.Error()
	return strings.Contains(msg, "embed: API returned 404") ||
		strings.Contains(msg, "embed: API returned 400") ||
		strings.Contains(msg, "embed: empty embedding in response")
}
