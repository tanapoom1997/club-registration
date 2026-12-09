// Package concurrency bounds how much CPU-heavy work runs at once (apps/api/src/concurrency-limit.ts).
package concurrency

import (
	"context"
	"errors"
)

// ErrInvalidMax is NewLimit's answer to a max below 1.
var ErrInvalidMax = errors.New("max must be a positive integer")

// Limit runs at most max tasks at once; later ones wait in arrival order. Used to keep Argon2
// hashing from taking every core, and with it the memory of every hash, at the same time.
//
// The slots are a buffered channel. Goroutines blocked sending on a full channel are queued and
// woken one at a time in the order they blocked, which is the arrival order the Node limit keeps.
type Limit struct {
	slots chan struct{}
}

// NewLimit returns a limit of max tasks at once.
func NewLimit(maxTasks int) (*Limit, error) {
	if maxTasks < 1 {
		return nil, ErrInvalidMax
	}
	return &Limit{slots: make(chan struct{}, maxTasks)}, nil
}

// Do waits for a slot, runs task and frees the slot however task ends (an error or a panic).
// A task still waiting when ctx ends is not run; Do returns ctx's error. The Node limit has no
// cancellation, but a request whose client left has nobody to hash for.
func (l *Limit) Do(ctx context.Context, task func() error) error {
	select {
	case l.slots <- struct{}{}:
	case <-ctx.Done():
		return ctx.Err()
	}
	defer func() { <-l.slots }()
	return task()
}
