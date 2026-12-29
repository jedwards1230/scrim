// Package keylock locks by name, so work on one canvas is serialized while
// others go on in parallel.
package keylock

import "sync"

// Map is a set of mutexes, one per key. The zero value is ready to use. A key
// takes memory only while somebody holds its lock or waits for it: requests may
// name ids that don't exist, so the keys are not bounded by the canvases.
type Map struct {
	mu sync.Mutex
	m  map[string]*entry
}

type entry struct {
	sync.Mutex
	users int // holding or waiting, guarded by Map.mu
}

// Lock locks key and returns the func that unlocks it. Calling that again does
// nothing, so it can't let go of somebody else's lock.
func (l *Map) Lock(key string) func() {
	l.mu.Lock()
	e := l.m[key]
	if e == nil {
		if l.m == nil {
			l.m = map[string]*entry{}
		}
		e = &entry{}
		l.m[key] = e
	}
	e.users++
	l.mu.Unlock()

	e.Lock()
	return sync.OnceFunc(func() {
		e.Unlock()
		l.mu.Lock()
		defer l.mu.Unlock()
		if e.users--; e.users == 0 {
			delete(l.m, key)
		}
	})
}
