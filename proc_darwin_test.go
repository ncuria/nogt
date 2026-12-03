package main

import (
	"os"
	"testing"
)

// The kernel lookup must see the same parents, ttys and names as ps, all the way up this test's
// own process chain.
func TestFastLookupMatchesPs(t *testing.T) {
	fast, ps := fastLookup(), psLookup()
	for pid := os.Getpid(); pid > 1; {
		fp, ft, fn, fok := fast(pid)
		pp, pt, pn, pok := ps(pid)
		if fp != pp || ft != pt || fn != pn || fok != pok {
			t.Errorf("pid %d: kernel (%d %q %q %v), ps (%d %q %q %v)", pid, fp, ft, fn, fok, pp, pt, pn, pok)
		}
		if !fok {
			break
		}
		pid = fp
	}
}
