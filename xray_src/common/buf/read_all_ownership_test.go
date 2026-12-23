//go:build !race

package buf

import (
	"errors"
	"runtime"
	"runtime/debug"
	"testing"
)

type auditFailingReader struct {
	buffers map[*byte]bool
	payload []byte
	err     error
}

func (r *auditFailingReader) Read(dst []byte) (int, error) {
	r.buffers[&dst[0]] = true
	n := copy(dst, r.payload)
	r.payload = r.payload[n:]
	if len(r.payload) == 0 {
		return n, r.err
	}
	return n, nil
}

func TestReadAllToBytesReleasesBuffersOnError(t *testing.T) {
	for _, size := range []int{0, 17, Size + 17} {
		t.Run(stringSize(size), func(t *testing.T) {
			// The race runtime randomly drops sync.Pool.Put values, so this
			// allocation probe is run without -race. A single P and disabled
			// GC make ordinary sync.Pool reuse deterministic.
			// These tests deliberately do not run in parallel.
			previousProcs := runtime.GOMAXPROCS(1)
			previousGC := debug.SetGCPercent(-1)
			t.Cleanup(func() {
				debug.SetGCPercent(previousGC)
				runtime.GOMAXPROCS(previousProcs)
			})

			// Start with an empty shared bytespool, including its victim cache.
			runtime.GC()
			runtime.GC()
			sentinel := errors.New("injected read failure")
			reader := &auditFailingReader{payload: make([]byte, size), err: sentinel, buffers: make(map[*byte]bool)}
			result, err := ReadAllToBytes(reader)
			if result != nil || !errors.Is(err, sentinel) {
				t.Fatalf("unexpected result: %v, %v", result, err)
			}

			var borrowed MultiBuffer
			defer func() { ReleaseMulti(borrowed) }()
			for range len(reader.buffers) {
				b := New()
				borrowed = append(borrowed, b)
				delete(reader.buffers, &b.v[0])
			}
			if len(reader.buffers) != 0 {
				t.Fatalf("read retained %d buffer(s)", len(reader.buffers))
			}
		})
	}
}

func stringSize(size int) string {
	switch size {
	case 0:
		return "empty"
	case 17:
		return "partial buffer"
	default:
		return "full and partial buffers"
	}
}
