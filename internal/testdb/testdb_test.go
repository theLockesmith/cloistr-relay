package testdb

import (
	"testing"
)

// fakeTB records whether the helper skipped or failed.
type fakeTB struct {
	testing.TB
	skipped, failed bool
}

func (f *fakeTB) Helper()               {}
func (f *fakeTB) Skipf(string, ...any)  { f.skipped = true }
func (f *fakeTB) Fatalf(string, ...any) { f.failed = true }
func (f *fakeTB) Cleanup(func())        {}

const unreachable = "postgres://postgres:postgres@127.0.0.1:1/none?sslmode=disable&connect_timeout=1"

func TestUnreachableFailsInCI(t *testing.T) {
	t.Setenv("CI", "true")
	t.Setenv("TEST_DATABASE_URL", unreachable)
	f := &fakeTB{TB: t}
	URL(f, "")
	if !f.failed || f.skipped {
		t.Fatalf("CI=true with no database: failed=%v skipped=%v, want a failure", f.failed, f.skipped)
	}
}

func TestUnreachableSkipsLocally(t *testing.T) {
	t.Setenv("CI", "")
	t.Setenv("TEST_DATABASE_URL", unreachable)
	f := &fakeTB{TB: t}
	URL(f, "")
	if !f.skipped || f.failed {
		t.Fatalf("local run with no database: failed=%v skipped=%v, want a skip", f.failed, f.skipped)
	}
}

func TestUnsetURLFailsInCI(t *testing.T) {
	t.Setenv("CI", "true")
	t.Setenv("TEST_DATABASE_URL", "")
	f := &fakeTB{TB: t}
	URL(f, "")
	if !f.failed {
		t.Fatal("CI=true with TEST_DATABASE_URL unset and no fallback did not fail")
	}
}
