package queue

import (
	"context"
	"sync"
)

// KeyedLocker serializes work by string key.
type KeyedLocker struct {
	mu    sync.Mutex
	locks map[string]*refCountedMutex
}

type refCountedMutex struct {
	sem                chan struct{}
	refs               int
	nextGen            uint64
	activeGen          uint64
	highestAcquiredGen uint64
	activeCancel       context.CancelFunc
	waiters            map[uint64]struct{}
	holder             *KeyedLocker
	key                string
}

// NewKeyedLocker creates a keyed mutex registry.
func NewKeyedLocker() *KeyedLocker {
	return &KeyedLocker{
		mu:    sync.Mutex{},
		locks: make(map[string]*refCountedMutex),
	}
}

// Lock acquires the mutex for key and returns an unlock function.
func (locker *KeyedLocker) Lock(key string) func() {
	locker.mu.Lock()
	entry := locker.getOrCreateLocked(key)
	locker.mu.Unlock()

	entry.sem <- struct{}{}

	var once sync.Once

	return func() {
		once.Do(func() {
			<-entry.sem
			entry.holder.release(entry)
		})
	}
}

// AcquirePreemptive cancels any active run for key, waits for the per-key lock
// while respecting parent cancellation, and returns a cancelable run context
// and its release function.
func (locker *KeyedLocker) AcquirePreemptive(
	parent context.Context,
	key string,
) (context.Context, func()) {
	if parent.Err() != nil {
		return parent, func() {}
	}

	locker.mu.Lock()
	entry := locker.getOrCreateLocked(key)
	entry.nextGen++
	generation := entry.nextGen
	entry.waiters[generation] = struct{}{}
	prevCancel := entry.activeCancel
	locker.mu.Unlock()

	if prevCancel != nil {
		prevCancel()
	}

	select {
	case entry.sem <- struct{}{}:
	case <-parent.Done():
		locker.mu.Lock()
		delete(entry.waiters, generation)
		locker.mu.Unlock()
		locker.release(entry)

		return parent, func() {}
	}

	locker.mu.Lock()
	delete(entry.waiters, generation)

	if parent.Err() != nil {
		locker.mu.Unlock()
		<-entry.sem
		locker.release(entry)

		return parent, func() {}
	}

	runCtx, cancel := context.WithCancel(parent)
	entry.activeCancel = cancel
	entry.activeGen = generation

	superseded := generation < entry.highestAcquiredGen
	if !superseded {
		entry.highestAcquiredGen = generation
		for waiterGen := range entry.waiters {
			if waiterGen > generation {
				superseded = true

				break
			}
		}
	}

	locker.mu.Unlock()

	if superseded {
		cancel()
	}

	var once sync.Once

	return runCtx, func() {
		once.Do(func() {
			cancel()

			locker.mu.Lock()
			if entry.activeGen == generation {
				entry.activeCancel = nil
			}

			locker.mu.Unlock()

			<-entry.sem
			entry.holder.release(entry)
		})
	}
}

func (locker *KeyedLocker) getOrCreateLocked(key string) *refCountedMutex {
	entry, ok := locker.locks[key]
	if !ok {
		entry = &refCountedMutex{
			sem:                make(chan struct{}, 1),
			refs:               0,
			nextGen:            0,
			activeGen:          0,
			highestAcquiredGen: 0,
			activeCancel:       nil,
			waiters:            make(map[uint64]struct{}),
			holder:             locker,
			key:                key,
		}
		locker.locks[key] = entry
	}

	entry.refs++

	return entry
}

func (locker *KeyedLocker) release(entry *refCountedMutex) {
	locker.mu.Lock()
	defer locker.mu.Unlock()

	entry.refs--
	if entry.refs > 0 {
		return
	}

	delete(locker.locks, entry.key)
}
