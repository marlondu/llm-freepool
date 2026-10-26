package ratelimit

import (
	"context"
	"testing"
	"time"
)

func TestNilBucketIsUnlimited(t *testing.T) {
	var b *Bucket
	if err := b.Wait(context.Background()); err != nil {
		t.Fatalf("Wait on a nil bucket: %v", err)
	}
	if !b.TryAcquire() {
		t.Error("TryAcquire on a nil bucket should succeed")
	}
	if b.Tokens() != -1 {
		t.Error("a nil bucket should report -1 tokens")
	}
}

func TestWiringFromRate(t *testing.T) {
	if New(0) != nil {
		t.Error("rate 0 should disable limiting")
	}
	b := New(60)
	if b.Capacity() != maxBurst {
		t.Errorf("capacity = %v, want the burst cap %d", b.Capacity(), maxBurst)
	}
	if perMinute := time.Minute / b.PerToken(); perMinute != 60 {
		t.Errorf("refill = %v/min, want 60", perMinute)
	}
	small := New(3)
	if small.Capacity() != 3 {
		t.Errorf("capacity for rate 3 = %v, want 3 (below the burst cap)", small.Capacity())
	}
}

func TestPacesAfterBurst(t *testing.T) {
	b := &Bucket{capacity: 2, tokens: 2, perToken: 40 * time.Millisecond, last: time.Now()}

	for i := 0; i < 2; i++ {
		start := time.Now()
		if err := b.Wait(context.Background()); err != nil {
			t.Fatalf("burst wait %d: %v", i, err)
		}
		if elapsed := time.Since(start); elapsed > 20*time.Millisecond {
			t.Fatalf("burst request %d waited %v; should be immediate", i, elapsed)
		}
	}

	start := time.Now()
	if err := b.Wait(context.Background()); err != nil {
		t.Fatalf("paced wait: %v", err)
	}
	if elapsed := time.Since(start); elapsed < 25*time.Millisecond {
		t.Fatalf("third request waited %v, want >= ~40ms of pacing", elapsed)
	}
}

func TestWaitRespectsContext(t *testing.T) {
	b := New(1) // one request per minute
	if err := b.Wait(context.Background()); err != nil {
		t.Fatalf("first wait: %v", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	if err := b.Wait(ctx); err == nil {
		t.Fatal("Wait should fail when the context expires before a token is free")
	}
}

func TestTryAcquire(t *testing.T) {
	b := &Bucket{capacity: 1, tokens: 1, perToken: time.Hour, last: time.Now()}
	if !b.TryAcquire() {
		t.Fatal("first TryAcquire should succeed")
	}
	if b.TryAcquire() {
		t.Fatal("second TryAcquire should fail while the bucket is empty")
	}
}
