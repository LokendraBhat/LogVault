package main

import (
	"context"
	"sync"
)

// fairSlots limits how much expensive work runs at once. Everybody first lines up
// behind their own earlier requests, so a burst from one user can't fill the main
// line and keep the others waiting.
type fairSlots struct {
	slots chan struct{}
	mu    sync.Mutex
	users map[string]*userLine
}

type userLine struct {
	slots chan struct{}
	n     int // requests running or waiting
}

func newFairSlots(n int) *fairSlots {
	return &fairSlots{slots: make(chan struct{}, n), users: map[string]*userLine{}}
}

func (f *fairSlots) take(ctx context.Context, user string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	f.mu.Lock()
	line := f.users[user]
	if line == nil {
		line = &userLine{slots: make(chan struct{}, cap(f.slots))}
		f.users[user] = line
	}
	line.n++
	f.mu.Unlock()

	select {
	case line.slots <- struct{}{}:
	case <-ctx.Done():
		f.leave(user)
		return ctx.Err()
	}
	select {
	case f.slots <- struct{}{}:
		return nil
	case <-ctx.Done():
		<-line.slots
		f.leave(user)
		return ctx.Err()
	}
}

func (f *fairSlots) release(user string) {
	<-f.slots
	f.mu.Lock()
	line := f.users[user]
	f.mu.Unlock()
	<-line.slots
	f.leave(user)
}

func (f *fairSlots) leave(user string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	line := f.users[user]
	if line.n--; line.n == 0 {
		delete(f.users, user)
	}
}
