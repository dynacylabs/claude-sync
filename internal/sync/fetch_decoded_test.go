package sync

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// decryptAndDecompress streams decrypt -> (optional) decompress instead of
// buffering each stage, so both the gzipped and legacy uncompressed forms
// must still round-trip, and the size bound must still apply without
// needing a multi-gigabyte payload to prove it.
func TestDecryptAndDecompressRoundTrip(t *testing.T) {
	machine := newTestMachine(t, newMockStorage())
	plaintext := []byte(strings.Repeat("hello streaming world ", 100))

	compressed, err := gzipCompress(plaintext)
	if err != nil {
		t.Fatalf("gzipCompress: %v", err)
	}
	encryptedGzip, err := machine.syncer.encryptor.Encrypt(compressed)
	if err != nil {
		t.Fatalf("Encrypt (gzip): %v", err)
	}

	got, err := machine.syncer.decryptAndDecompress(bytes.NewReader(encryptedGzip), maxDecompressedSize)
	if err != nil {
		t.Fatalf("decryptAndDecompress (gzip): %v", err)
	}
	if string(got) != string(plaintext) {
		t.Errorf("gzip round trip mismatch: got %d bytes, want %d", len(got), len(plaintext))
	}

	// Backward-compat: a remote blob encrypted but never gzip-compressed.
	encryptedPlain, err := machine.syncer.encryptor.Encrypt(plaintext)
	if err != nil {
		t.Fatalf("Encrypt (plain): %v", err)
	}
	got, err = machine.syncer.decryptAndDecompress(bytes.NewReader(encryptedPlain), maxDecompressedSize)
	if err != nil {
		t.Fatalf("decryptAndDecompress (plain): %v", err)
	}
	if string(got) != string(plaintext) {
		t.Errorf("plain round trip mismatch: got %d bytes, want %d", len(got), len(plaintext))
	}
}

// A payload over the caller's limit must error rather than be silently
// truncated — exercised with a tiny limit instead of a multi-gigabyte
// payload, since decryptAndDecompress takes the bound as a parameter.
func TestDecryptAndDecompressEnforcesLimit(t *testing.T) {
	machine := newTestMachine(t, newMockStorage())
	plaintext := []byte(strings.Repeat("x", 1000))

	encrypted, err := machine.syncer.encryptor.Encrypt(plaintext)
	if err != nil {
		t.Fatalf("Encrypt: %v", err)
	}

	if _, err := machine.syncer.decryptAndDecompress(bytes.NewReader(encrypted), 10); err == nil {
		t.Error("expected an error when decrypted size exceeds the limit")
	}
}

// withLargeObjectLimit must cap how many large objects run at once,
// independent of the much larger defaultWorkers pool, so a bucket full of
// multi-gigabyte transcripts can't multiply peak memory by defaultWorkers.
// Small objects must bypass the gate entirely and run with full
// parallelism.
func TestWithLargeObjectLimitCapsLargeConcurrencyNotSmall(t *testing.T) {
	const workers = defaultWorkers // more than largeObjectConcurrency

	runAndMeasurePeakConcurrency := func(size int64) int32 {
		var current, peak int32
		var wg sync.WaitGroup
		for i := 0; i < workers; i++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				_ = withLargeObjectLimit(size, func() error {
					n := atomic.AddInt32(&current, 1)
					for {
						p := atomic.LoadInt32(&peak)
						if n <= p || atomic.CompareAndSwapInt32(&peak, p, n) {
							break
						}
					}
					time.Sleep(20 * time.Millisecond)
					atomic.AddInt32(&current, -1)
					return nil
				})
			}()
		}
		wg.Wait()
		return atomic.LoadInt32(&peak)
	}

	if peak := runAndMeasurePeakConcurrency(largeObjectThreshold); peak > largeObjectConcurrency {
		t.Errorf("peak concurrency for large objects = %d, want <= %d", peak, largeObjectConcurrency)
	}
	if peak := runAndMeasurePeakConcurrency(largeObjectThreshold - 1); peak != workers {
		t.Errorf("peak concurrency for small objects = %d, want all %d to run unthrottled", peak, workers)
	}
}

// Pull gates on task.remoteObj.Size * pullSizeEstimateFactor, not the raw
// compressed size, because a highly compressible multi-gigabyte transcript
// can have a small compressed size and would otherwise bypass the
// large-object cap entirely. This pins the relationship between the two
// constants: a compressed size comfortably under the threshold on its own
// must still be caught once the estimate is applied.
func TestPullSizeEstimateFactorCatchesHighlyCompressibleObjects(t *testing.T) {
	const compressedSize = 3 * 1024 * 1024
	if compressedSize >= largeObjectThreshold {
		t.Fatalf("test setup is wrong: %d should be under largeObjectThreshold (%d) on its own", compressedSize, largeObjectThreshold)
	}
	if compressedSize*pullSizeEstimateFactor < largeObjectThreshold {
		t.Errorf("pullSizeEstimateFactor (%d) is too small: a %d-byte compressed object isn't treated as potentially large", pullSizeEstimateFactor, compressedSize)
	}
}

// raceInjectingStorage simulates a live process appending to the local file
// at the exact moment uploadFile hands the already-read bytes off to
// storage.Upload — the race the localForm fix closes for every synced file,
// not just history.jsonl.
type raceInjectingStorage struct {
	*mockStorage
	path     string
	extra    []byte
	appended bool
}

func (r *raceInjectingStorage) Upload(ctx context.Context, key string, data []byte) error {
	if !r.appended {
		r.appended = true
		f, err := os.OpenFile(r.path, os.O_APPEND|os.O_WRONLY, 0600)
		if err != nil {
			return err
		}
		if _, err := f.Write(r.extra); err != nil {
			_ = f.Close()
			return err
		}
		if err := f.Close(); err != nil {
			return err
		}
	}
	return r.mockStorage.Upload(ctx, key, data)
}

// uploadFile must record the state hash of the bytes it actually read and
// uploaded, not whatever is on disk by the time it gets around to hashing —
// otherwise a concurrent append between the read and the (previously
// disk-re-reading) hash step gets marked "already uploaded" and the next
// push silently skips it. This used to only hold for history.jsonl; it must
// hold for every file.
func TestUploadFileHashesBytesActuallyUploadedNotRacedDiskContent(t *testing.T) {
	store := newMockStorage()
	machine := newTestMachine(t, store)
	ctx := context.Background()

	const relPath = "settings.json"
	fullPath := filepath.Join(machine.claudeDir, relPath)
	original := []byte(`{"a":1}`)
	if err := os.WriteFile(fullPath, original, 0600); err != nil {
		t.Fatal(err)
	}

	raceStore := &raceInjectingStorage{mockStorage: store, path: fullPath, extra: []byte("RACE")}
	machine.syncer.storage = raceStore

	if err := machine.syncer.uploadFile(ctx, relPath); err != nil {
		t.Fatalf("uploadFile: %v", err)
	}

	st := machine.syncer.state.GetFile(relPath)
	if st == nil {
		t.Fatal("expected a state entry after upload")
	}
	if st.Hash != HashBytes(original) {
		t.Errorf("state hash should match the bytes actually read and uploaded (pre-race); got a different hash")
	}
	onDiskHash, err := HashFile(fullPath)
	if err != nil {
		t.Fatal(err)
	}
	if st.Hash == onDiskHash {
		t.Error("state hash should not match the raced-onto-disk content, or the next push would wrongly skip the appended bytes")
	}
}
