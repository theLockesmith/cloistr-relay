package commitgate

import (
	"context"
	"sync"
	"testing"
)

func TestAbandonBeforeClaimWins(t *testing.T) {
	g := New()
	if !g.Abandon() {
		t.Fatal("Abandon on a running write reported false")
	}
	if !g.Abandoned() {
		t.Fatal("Abandoned false after Abandon")
	}
	if g.ClaimCommit() {
		t.Fatal("ClaimCommit succeeded after Abandon: an abandoned write would commit")
	}
}

func TestClaimBeforeAbandonWins(t *testing.T) {
	g := New()
	if !g.ClaimCommit() {
		t.Fatal("ClaimCommit on a running write reported false")
	}
	if g.Abandon() {
		t.Fatal("Abandon succeeded after ClaimCommit: the waiter would think a committing write rolled back")
	}
	if g.Abandoned() {
		t.Fatal("Abandoned true after a claimed commit")
	}
}

func TestExactlyOneSideWins(t *testing.T) {
	for i := 0; i < 1000; i++ {
		g := New()
		var abandon, claim bool
		var wg sync.WaitGroup
		wg.Add(2)
		go func() { defer wg.Done(); abandon = g.Abandon() }()
		go func() { defer wg.Done(); claim = g.ClaimCommit() }()
		wg.Wait()
		if abandon == claim {
			t.Fatalf("round %d: abandon=%v claim=%v, want exactly one", i, abandon, claim)
		}
	}
}

func TestNilGateNeverAbandons(t *testing.T) {
	g := From(context.Background())
	if g != nil {
		t.Fatal("From on a bare context returned a gate")
	}
	if g.Abandoned() || g.Abandon() || !g.ClaimCommit() {
		t.Fatal("nil gate must let the write commit")
	}
	h := New()
	if From(With(context.Background(), h)) != h {
		t.Fatal("With/From round trip lost the gate")
	}
}
