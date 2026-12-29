package cache

import "sync"

type call[T any] struct {
	wg  sync.WaitGroup
	val T
	err error
}

// Singleflight collapses concurrent calls for the same key into a single
// in-flight execution, preventing upstream cache stampedes.
type Singleflight[T any] struct {
	mu    sync.Mutex
	calls map[string]*call[T]
}

// Do executes fn at most once for any concurrent callers sharing key.
func (g *Singleflight[T]) Do(key string, fn func() (T, error)) (T, error) {
	g.mu.Lock()
	if g.calls == nil {
		g.calls = make(map[string]*call[T])
	}
	if c, ok := g.calls[key]; ok {
		g.mu.Unlock()
		c.wg.Wait()
		return c.val, c.err
	}
	c := &call[T]{}
	c.wg.Add(1)
	g.calls[key] = c
	g.mu.Unlock()

	defer func() {
		g.mu.Lock()
		delete(g.calls, key)
		g.mu.Unlock()
		c.wg.Done()
	}()

	c.val, c.err = fn()
	return c.val, c.err
}
