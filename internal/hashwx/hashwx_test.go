package hashwx

import (
	"sync"
	"testing"
)

func testSeed() *[SeedSize]byte {
	var seed [SeedSize]byte
	for i := range seed {
		seed[i] = byte(i*7 + 1)
	}
	return &seed
}

// Vectors cross-checked against the compiled, interpreted and wasm2js backends in Node.
func TestHash(t *testing.T) {
	for _, tt := range []struct {
		nonce uint64
		want  uint64
	}{
		{0, 0x357513be76f6b36f},
		{123456789, 0xb718607ba06cbfbc},
	} {
		got, err := Hash(testSeed(), tt.nonce)
		if err != nil {
			t.Fatal(err)
		}
		if got != tt.want {
			t.Errorf("Hash(seed, %d) = %016x, want %016x", tt.nonce, got, tt.want)
		}
	}
}

func TestHashConcurrent(t *testing.T) {
	want, err := Hash(testSeed(), 42)
	if err != nil {
		t.Fatal(err)
	}

	var wg sync.WaitGroup
	for range 32 {
		wg.Go(func() {
			for range 8 {
				got, err := Hash(testSeed(), 42)
				if err != nil {
					t.Error(err)
					return
				}
				if got != want {
					t.Errorf("got %016x, want %016x", got, want)
				}
			}
		})
	}
	wg.Wait()
}

func BenchmarkHash(b *testing.B) {
	seed := testSeed()
	for i := range b.N {
		if _, err := Hash(seed, uint64(i)); err != nil {
			b.Fatal(err)
		}
	}
}
