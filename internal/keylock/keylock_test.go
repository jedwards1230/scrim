package keylock

import (
	"strconv"
	"sync"
	"testing"
)

func TestLockExcludesAndForgets(t *testing.T) {
	var l Map
	counts := make([]int, 3) // unguarded, so the race detector checks the locks
	var wg sync.WaitGroup
	for i := range 300 {
		wg.Go(func() {
			key := i % len(counts)
			defer l.Lock(strconv.Itoa(key))()
			counts[key]++
		})
	}
	wg.Wait()
	for key, n := range counts {
		if n != 100 {
			t.Errorf("key %d was locked %d times, want 100", key, n)
		}
	}
	if len(l.m) != 0 {
		t.Errorf("%d keys kept with nobody using them", len(l.m))
	}
}

func TestOtherKeysAreFree(t *testing.T) {
	var l Map
	defer l.Lock("a")()
	l.Lock("b")() // deadlocks if keys share a lock
}

func TestSecondUnlockDoesNothing(t *testing.T) {
	var l Map
	unlock := l.Lock("a")
	unlock()
	defer l.Lock("a")()
	unlock()
	if e := l.m["a"]; e == nil || e.users != 1 || e.TryLock() {
		t.Error("the next holder lost the lock")
	}
}
