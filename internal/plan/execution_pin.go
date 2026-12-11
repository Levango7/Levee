// Package plan carries the canonical artifact contract. This file adds the
// execution pin: the hash of the artifact an apply/retry gate verified.
//
// The engine reloads the plan by change id because it cannot hold a store
// transaction across the gate. That reload is what a concurrent PlanChange
// can exploit: it writes a different artifact and hash, and the reload sees a
// self-consistent new pair. The pin travels in the context so the engine can
// refuse to execute anything whose hash is not the one the gate approved.
// Empty means "no gate was involved" (direct engine tests, rollback paths that
// reconcile persisted state independently).
package plan

import "context"

type expectedPlanHashKey struct{}

// WithExpectedPlanHash pins the execution to the artifact hash the caller
// verified. Callers that gate an execution must set it.
func WithExpectedPlanHash(ctx context.Context, hash string) context.Context {
	if hash == "" {
		return ctx
	}
	return context.WithValue(ctx, expectedPlanHashKey{}, hash)
}

// ExpectedPlanHash returns the pinned artifact hash, or "" when none.
func ExpectedPlanHash(ctx context.Context) string {
	if ctx == nil {
		return ""
	}
	hash, _ := ctx.Value(expectedPlanHashKey{}).(string)
	return hash
}
