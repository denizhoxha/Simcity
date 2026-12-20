package agents

import "testing"

// Issue #2: unused section shares are redistributed to the sections that
// overflow, in the order private, public, notes; a section never gets
// more than its demand, and carryover is not part of the split.
func TestAllocateBudgetShares(t *testing.T) {
	pb := DefaultPromptBudget() // .30 private, .45 public, .15 notes, .10 carryover

	// remainder 1000: shares are priv 300, pub 450, notes 150.
	// Private over demand, public and notes under -> public and notes
	// release everything they do not need to private.
	priv, pub, notes := allocateBudgetShares(pb, 1000, 2000, 100, 0)
	if priv != 800 || pub != 100 || notes != 0 {
		t.Fatalf("allocate = %d/%d/%d, want 800/100/0", priv, pub, notes)
	}

	// Private AND public over demand: private is served first; notes'
	// release goes to private, nothing is left for public.
	priv, pub, notes = allocateBudgetShares(pb, 1000, 2000, 2000, 0)
	if priv != 450 || pub != 450 || notes != 0 {
		t.Fatalf("allocate = %d/%d/%d, want 450/450/0 (private first)", priv, pub, notes)
	}

	// Everything under demand: each section keeps exactly what it needs;
	// the rest is not given anywhere.
	priv, pub, notes = allocateBudgetShares(pb, 1000, 10, 20, 30)
	if priv != 10 || pub != 20 || notes != 30 {
		t.Fatalf("allocate = %d/%d/%d, want 10/20/30", priv, pub, notes)
	}

	// A section never receives more than what is released: notes take the
	// full release on top of their share.
	priv, pub, notes = allocateBudgetShares(pb, 1000, 100, 20, 5000)
	if priv != 100 || pub != 20 || notes != 780 {
		t.Fatalf("allocate = %d/%d/%d, want 100/20/780", priv, pub, notes)
	}

	// Deterministic: the same inputs give the same result.
	for i := 0; i < 10; i++ {
		a, b, c := allocateBudgetShares(pb, 1000, 2000, 100, 0)
		if a != 800 || b != 100 || c != 0 {
			t.Fatalf("non-deterministic allocation: %d/%d/%d", a, b, c)
		}
	}
}
