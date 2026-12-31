package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"sync"
	"time"
)

const (
	defaultLockLease = 5 * time.Minute
	defaultLockRenew = 1 * time.Minute
)

type leaseLock struct {
	Owner      string    `json:"owner"`
	AcquiredAt time.Time `json:"acquiredAt"`
	ExpiresAt  time.Time `json:"expiresAt"`
}

type indexLock struct {
	gcs        *gcsClient
	object     string
	owner      string
	lease      time.Duration
	renewEvery time.Duration
	now        func() time.Time

	mu        sync.Mutex
	gen       int64
	expiresAt time.Time
	lost      bool
}

func newIndexLock(gcs *gcsClient, owner string, lease, renewEvery time.Duration, now func() time.Time) *indexLock {
	return newObjectLock(gcs, lockObject, owner, lease, renewEvery, now)
}

func newObjectLock(gcs *gcsClient, object, owner string, lease, renewEvery time.Duration, now func() time.Time) *indexLock {
	return &indexLock{
		gcs:        gcs,
		object:     object,
		owner:      owner,
		lease:      lease,
		renewEvery: renewEvery,
		now:        now,
	}
}

func (l *indexLock) acquire(ctx context.Context) (acquired bool, holder string, err error) {
	for range 5 {
		now := l.now().UTC()
		payload, err := json.Marshal(leaseLock{
			Owner:      l.owner,
			AcquiredAt: now,
			ExpiresAt:  now.Add(l.lease),
		})
		if err != nil {
			return false, "", err
		}

		zero := int64(0)
		meta, err := l.gcs.put(ctx, l.object, "application/json", bytes.NewReader(payload), int64(len(payload)), &zero)
		if err == nil {
			l.mu.Lock()
			l.gen, l.expiresAt = meta.Generation, now.Add(l.lease)
			l.mu.Unlock()
			return true, "", nil
		}
		if !errors.Is(err, errPreconditionFailed) {
			return false, "", fmt.Errorf("acquire lock: %w", err)
		}

		data, existingMeta, err := l.gcs.get(ctx, l.object, "")
		if errors.Is(err, errNotFound) {
			continue
		}
		if err != nil {
			return false, "", fmt.Errorf("read existing lock: %w", err)
		}

		var existing leaseLock
		if err := json.Unmarshal(data, &existing); err == nil && now.Before(existing.ExpiresAt) {
			return false, existing.Owner, nil
		}

		gen := existingMeta.Generation
		meta, err = l.gcs.put(ctx, l.object, "application/json", bytes.NewReader(payload), int64(len(payload)), &gen)
		if err == nil {
			l.mu.Lock()
			l.gen, l.expiresAt = meta.Generation, now.Add(l.lease)
			l.mu.Unlock()
			return true, "", nil
		}
		if errors.Is(err, errPreconditionFailed) {
			return false, existing.Owner, nil
		}
		return false, "", fmt.Errorf("take over expired lock: %w", err)
	}
	return false, "", errors.New("acquire lock: too many concurrent changes")
}

func (l *indexLock) startRenewal(ctx context.Context, cancel context.CancelFunc) func() {
	done := make(chan struct{})
	stopCh := make(chan struct{})
	go func() {
		defer close(done)
		ticker := time.NewTicker(l.renewEvery)
		defer ticker.Stop()
		for {
			select {
			case <-stopCh:
				return
			case <-ctx.Done():
				return
			case <-ticker.C:
				l.mu.Lock()
				gen, exp := l.gen, l.expiresAt
				l.mu.Unlock()

				now := l.now().UTC()
				payload, err := json.Marshal(leaseLock{
					Owner:      l.owner,
					AcquiredAt: now,
					ExpiresAt:  now.Add(l.lease),
				})
				if err != nil {
					continue
				}
				meta, err := l.gcs.put(ctx, l.object, "application/json", bytes.NewReader(payload), int64(len(payload)), &gen)
				if err == nil {
					l.mu.Lock()
					l.gen, l.expiresAt = meta.Generation, now.Add(l.lease)
					l.mu.Unlock()
					continue
				}
				if errors.Is(err, errPreconditionFailed) || errors.Is(err, errNotFound) || !now.Before(exp) {
					l.mu.Lock()
					l.lost = true
					l.mu.Unlock()
					fmt.Fprintf(os.Stderr, "index lock lost, aborting run: %v\n", err)
					cancel()
					return
				}
				fmt.Fprintf(os.Stderr, "warning: lock renewal failed (will retry): %v\n", err)
			}
		}
	}()
	var once sync.Once
	return func() {
		once.Do(func() {
			close(stopCh)
			<-done
		})
	}
}

func (l *indexLock) release() {
	l.mu.Lock()
	gen, lost := l.gen, l.lost
	l.mu.Unlock()
	if gen == 0 || lost {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := l.gcs.delete(ctx, l.object, &gen); err != nil &&
		!errors.Is(err, errNotFound) && !errors.Is(err, errPreconditionFailed) {
		fmt.Fprintf(os.Stderr, "warning: release lock: %v\n", err)
	}
}
