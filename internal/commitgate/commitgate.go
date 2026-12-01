// Package commitgate lets the caller waiting on a database write abandon it
// before it commits, and lets the writer find out.
//
// The event budget answers the client at its deadline; a transaction it has
// stopped waiting for must not commit afterwards, or the client would be told
// "try again" about an event that was in fact stored with its previous version
// gone. The two sides race for one transition: the waiter's Abandon and the
// writer's ClaimCommit. Whichever comes first wins, so a write is either
// abandoned (and rolls back) or committing (and the waiter knows it may land).
package commitgate

import (
	"context"
	"sync/atomic"
)

const (
	running int32 = iota
	committing
	abandoned
)

// Gate is one write's commit decision. A nil *Gate never abandons.
type Gate struct{ state atomic.Int32 }

// New returns a Gate for a write that has not yet committed.
func New() *Gate { return &Gate{} }

// Abandon marks the write abandoned. It reports false if the writer had
// already claimed the commit, in which case the write may still land.
func (g *Gate) Abandon() bool {
	if g == nil {
		return false
	}
	return g.state.CompareAndSwap(running, abandoned) || g.state.Load() == abandoned
}

// Abandoned reports whether the waiter has given up; the writer should roll
// back at its next step.
func (g *Gate) Abandoned() bool {
	return g != nil && g.state.Load() == abandoned
}

// ClaimCommit is the writer's last step before COMMIT. It reports false if the
// write was abandoned, in which case the writer must roll back.
func (g *Gate) ClaimCommit() bool {
	if g == nil {
		return true
	}
	return g.state.CompareAndSwap(running, committing) || g.state.Load() == committing
}

type key struct{}

// With returns ctx carrying g.
func With(ctx context.Context, g *Gate) context.Context { return context.WithValue(ctx, key{}, g) }

// From returns the Gate on ctx, or nil.
func From(ctx context.Context) *Gate {
	g, _ := ctx.Value(key{}).(*Gate)
	return g
}
