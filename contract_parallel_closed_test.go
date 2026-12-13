// Copyright 2026 Forkcloser. All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package xz_test

import (
	"bytes"
	"errors"
	"io"
	"runtime"
	"testing"
	"time"

	"github.com/forkcloser/go-xz/v2"
)

// held waits for the heap to be within bound of before, a worker that was
// told to stop being given the time to, and returns what it is over before
// when it gives up.
func held(before uint64, bound int64) int64 {
	var grown int64

	for deadline := time.Now().Add(5 * time.Second); ; time.Sleep(10 * time.Millisecond) {
		grown = int64(live()) - int64(before)
		if grown <= bound || time.Now().After(deadline) {
			return grown
		}
	}
}

// rest is the heap once collections free nothing more: what an earlier
// reader left goes in more than one, its cleanup running between them.
func rest() uint64 {
	for last := live(); ; {
		now := live()
		if now >= last {
			return now
		}

		last = now
	}
}

// parked is a writer whose first Write says it is there and waits to be
// let go; it then takes what it is given, or fails if it has an error to
// fail with.
type parked struct {
	in, out chan struct{}
	err     error
	met     bool
}

func (w *parked) Write(p []byte) (int, error) {
	if !w.met {
		w.met = true

		close(w.in)
		<-w.out
	}

	if w.err != nil {
		return 0, w.err
	}

	return len(p), nil
}

// closedUnder closes reader from this goroutine while another is inside
// its WriteTo, in a Write that does not return until the Close has; the
// writer then fails with failure, or takes the block when that is nil.
// The copy ends as a closed reader's either way.
func closedUnder(t *testing.T, reader io.ReadCloser, failure error) {
	t.Helper()

	writer := &parked{in: make(chan struct{}), out: make(chan struct{}), err: failure}
	copied := make(chan error, 1)

	go func() {
		_, err := io.Copy(writer, reader)
		copied <- err
	}()

	<-writer.in

	if err := reader.Close(); err != nil {
		t.Errorf("Close: %v", err)
	}

	close(writer.out)

	if err := <-copied; !errors.Is(err, xz.ErrClosed) {
		t.Errorf("the copy ended with %v", err)
	}
}

// slow is a writer that takes its time, so that the blocks of what is
// copied to it are decoded well before they are asked for.
type slow struct{}

func (slow) Write(p []byte) (int, error) {
	time.Sleep(20 * time.Microsecond)

	return len(p), nil
}

// onlyReader hides a reader's WriteTo.
type onlyReader struct{ io.Reader }

// TestContractReaderWithWorkersDoneHoldsNoBlock: a reader with workers that
// was closed, or that was read to its end, holds none of the blocks it
// decoded for as long as its program keeps it: closed before a read, after
// one byte, after its end by Read and by WriteTo, at its end and not
// closed, and closed from another goroutine under a WriteTo whose writer
// does not return before the Close has, whether that writer then fails or
// takes the block. It runs alone: it measures the heap.
//
//nolint:paralleltest // the heap it measures is every test's
func TestContractReaderWithWorkersDoneHoldsNoBlock(t *testing.T) {
	const (
		blockSize = 8 << 20
		blocks    = 16
	)

	file := zeroBlocks(t, blocks, blockSize)

	for _, tc := range []struct {
		name string
		use  func(t *testing.T, reader io.ReadCloser)
	}{
		{"closed before a read", func(t *testing.T, reader io.ReadCloser) {
			t.Helper()

			if err := reader.Close(); err != nil {
				t.Errorf("Close: %v", err)
			}
		}},
		{"closed after one byte", func(t *testing.T, reader io.ReadCloser) {
			t.Helper()

			if _, err := io.ReadFull(reader, make([]byte, 1)); err != nil {
				t.Error(err)
			}

			if err := reader.Close(); err != nil {
				t.Errorf("Close: %v", err)
			}
		}},
		{"read to its end by Read, then closed", func(t *testing.T, reader io.ReadCloser) {
			t.Helper()

			if n, err := io.Copy(io.Discard, onlyReader{reader}); err != nil || n != blocks*blockSize {
				t.Errorf("%d bytes, %v", n, err)
			}

			if err := reader.Close(); err != nil {
				t.Errorf("Close: %v", err)
			}
		}},
		{"read to its end by WriteTo, then closed", func(t *testing.T, reader io.ReadCloser) {
			t.Helper()

			if n, err := io.Copy(io.Discard, reader); err != nil || n != blocks*blockSize {
				t.Errorf("%d bytes, %v", n, err)
			}

			if err := reader.Close(); err != nil {
				t.Errorf("Close: %v", err)
			}
		}},
		{"read to its end, not closed", func(t *testing.T, reader io.ReadCloser) {
			t.Helper()

			if n, err := io.Copy(io.Discard, reader); err != nil || n != blocks*blockSize {
				t.Errorf("%d bytes, %v", n, err)
			}
		}},
		{"closed under a WriteTo whose writer then fails", func(t *testing.T, reader io.ReadCloser) {
			t.Helper()
			closedUnder(t, reader, errors.New("the writer was let go"))
		}},
		{"closed under a WriteTo whose writer then takes the block", func(t *testing.T, reader io.ReadCloser) {
			t.Helper()
			closedUnder(t, reader, nil)
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			before := rest()

			reader, err := xz.NewReader(bytes.NewReader(file), xz.WithWorkers(4))
			if err != nil {
				t.Fatal(err)
			}

			tc.use(t, reader)

			if grown := held(before, blockSize/2); grown > blockSize/2 {
				t.Errorf("the reader holds %d MiB more than before it was made", grown>>20)
			}

			runtime.KeepAlive(reader)
		})
	}
}

// TestContractReaderWithWorkersClosedUnderAReadHoldsNoBlock: a reader
// closed from another goroutine while a Read is between two blocks, the
// next one decoded and waiting for it, holds none either. The moment cannot
// be chosen, so it is tried many times, at different distances from the
// first read, of a reader slower than its workers, and the readers are all
// kept. It runs alone: it measures the heap.
//
//nolint:paralleltest // the heap it measures is every test's
func TestContractReaderWithWorkersClosedUnderAReadHoldsNoBlock(t *testing.T) {
	const (
		blockSize = 1 << 20
		blocks    = 32
		rounds    = 96
	)

	file := zeroBlocks(t, blocks, blockSize)
	before := rest()
	readers := make([]io.ReadCloser, 0, rounds)

	for round := range rounds {
		reader, err := xz.NewReader(bytes.NewReader(file), xz.WithWorkers(4))
		if err != nil {
			t.Fatal(err)
		}

		readers = append(readers, reader)
		reading := make(chan struct{})
		read := make(chan error, 1)

		go func() {
			close(reading)

			_, err := io.Copy(slow{}, onlyReader{reader})
			read <- err
		}()

		<-reading
		time.Sleep(time.Duration(1+round%8) * 500 * time.Microsecond)

		if err := reader.Close(); err != nil {
			t.Errorf("Close: %v", err)
		}

		// A copy that was faster than the Close ended well.
		if err := <-read; err != nil && !errors.Is(err, xz.ErrClosed) {
			t.Errorf("the copy ended with %v", err)
		}
	}

	if grown := held(before, 4*blockSize); grown > 4*blockSize {
		t.Errorf("%d closed readers hold %d MiB more than before they were made", rounds, grown>>20)
	}

	runtime.KeepAlive(readers)
}
