package queue

import (
	"context"
	"errors"
	"testing"
	"time"
)

func TestKeyedLockerAcquirePreemptiveCancelsActiveRun(t *testing.T) {
	locker := NewKeyedLocker()
	parent := context.Background()

	// First caller acquires the key and starts working.
	runCtx1, release1 := locker.AcquirePreemptive(parent, "org/repo#1")
	if runCtx1.Err() != nil {
		t.Fatalf("first caller runCtx.Err() = %v, want nil", runCtx1.Err())
	}

	// Second caller on the same key must cancel the first caller immediately
	// and wait until the first caller calls release1.
	acquired2 := make(chan struct{})
	var (
		runCtx2  context.Context
		release2 func()
	)

	go func() {
		runCtx2, release2 = locker.AcquirePreemptive(parent, "org/repo#1")
		close(acquired2)
	}()

	select {
	case <-runCtx1.Done():
	case <-time.After(250 * time.Millisecond):
		t.Fatal("first caller was not canceled by second caller")
	}

	if !errors.Is(runCtx1.Err(), context.Canceled) {
		t.Fatalf("first caller runCtx.Err() = %v, want context.Canceled", runCtx1.Err())
	}

	select {
	case <-acquired2:
		t.Fatal("second caller acquired lock before first caller released")
	case <-time.After(20 * time.Millisecond):
	}

	release1()

	select {
	case <-acquired2:
	case <-time.After(250 * time.Millisecond):
		t.Fatal("second caller did not acquire lock after first caller released")
	}

	if runCtx2.Err() != nil {
		t.Fatalf("second caller runCtx.Err() = %v, want nil", runCtx2.Err())
	}

	// Third caller preempts the second caller and verifies generation tracking.
	acquired3 := make(chan struct{})
	var (
		runCtx3  context.Context
		release3 func()
	)

	go func() {
		runCtx3, release3 = locker.AcquirePreemptive(parent, "org/repo#1")
		close(acquired3)
	}()

	select {
	case <-runCtx2.Done():
	case <-time.After(250 * time.Millisecond):
		t.Fatal("second caller was not canceled by third caller")
	}

	release2()

	select {
	case <-acquired3:
	case <-time.After(250 * time.Millisecond):
		t.Fatal("third caller did not acquire lock after second caller released")
	}

	if runCtx3.Err() != nil {
		t.Fatalf("third caller runCtx.Err() = %v, want nil", runCtx3.Err())
	}

	// A different key runs concurrently without canceling the active key.
	runCtxOther, releaseOther := locker.AcquirePreemptive(parent, "org/repo#2")
	if runCtxOther.Err() != nil {
		t.Fatalf("other key runCtx.Err() = %v, want nil", runCtxOther.Err())
	}

	if runCtx3.Err() != nil {
		t.Fatalf("third caller canceled by unrelated key: %v", runCtx3.Err())
	}

	releaseOther()
	release3()
}

func TestKeyedLockerAcquirePreemptiveRespectsParentCancelWhileWaiting(t *testing.T) {
	locker := NewKeyedLocker()

	runCtx1, release1 := locker.AcquirePreemptive(context.Background(), "org/repo#9")
	defer release1()

	waitParent, cancelWait := context.WithCancel(context.Background())

	done := make(chan context.Context, 1)
	go func() {
		ctx, release := locker.AcquirePreemptive(waitParent, "org/repo#9")
		release()
		done <- ctx
	}()

	select {
	case <-runCtx1.Done():
	case <-time.After(250 * time.Millisecond):
		t.Fatal("first caller was not canceled by waiting caller")
	}

	cancelWait()

	select {
	case gotCtx := <-done:
		if !errors.Is(gotCtx.Err(), context.Canceled) {
			t.Fatalf("waiting caller ctx.Err() = %v, want context.Canceled", gotCtx.Err())
		}
	case <-time.After(250 * time.Millisecond):
		t.Fatal("waiting caller did not exit when parent canceled")
	}
}
