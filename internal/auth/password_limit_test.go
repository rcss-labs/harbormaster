package auth

import (
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// Each argon2id run holds 64 MiB, so the number running at once is capped: a burst of sign-in requests must
// queue rather than multiply that memory.
func TestPasswordHashing_ConcurrencyIsCapped(t *testing.T) {
	var running, peak atomic.Int32
	real := argonIDKey
	argonIDKey = func(password, salt []byte, passes, memory uint32, threads uint8, keyLen uint32) []byte {
		now := running.Add(1)
		for {
			seen := peak.Load()
			if now <= seen || peak.CompareAndSwap(seen, now) {
				break
			}
		}
		time.Sleep(20 * time.Millisecond)
		running.Add(-1)
		return make([]byte, keyLen)
	}
	t.Cleanup(func() { argonIDKey = real })

	var wg sync.WaitGroup
	for range 40 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, _ = VerifyPassword(dummyHash, "some-password-x")
			_, _ = HashPassword("some-password-x")
		}()
	}
	wg.Wait()
	if got := peak.Load(); got > maxConcurrentHashes {
		t.Fatalf("%d argon2 runs at once, want at most %d", got, maxConcurrentHashes)
	}
	if peak.Load() < 2 {
		t.Fatalf("peak = %d: the cap should still allow hashes to run in parallel", peak.Load())
	}
}
