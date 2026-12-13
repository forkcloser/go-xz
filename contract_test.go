// Copyright 2026 Forkcloser. All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

// The contract tests hold the package to the .xz file format specification
// through the reference container (reference_test.go), written from the
// specification and decoding its payload with the reference LZMA decoder,
// so nothing here is checked against the package itself:
//
//   - What the writer produces, the reference parses to the input, with
//     the check type, the block count and the sizes the configuration asked
//     for.
//   - What the reference writes, both readers decode to the input: every
//     check type, sizes present and absent, one block, several, empty
//     blocks, several streams with and without padding.
//   - What the reference refuses, both readers refuse, as ErrCorrupt,
//     ErrUnsupported or io.ErrUnexpectedEOF; what it parses, both decode to
//     the same bytes: every byte flipped, every byte zeroed and every
//     truncation of a corpus of files, and an index whose records lie
//     about a block under a recomputed CRC.
//   - The parallel reader's WriteTo delivers the same bytes and counts
//     them; a writer's failure, or a writer that accepts nothing, ends it.

package xz_test

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"hash/crc32"
	"io"
	"math"
	"math/rand/v2"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/forkcloser/go-xz/v2"
	"github.com/forkcloser/go-xz/v2/lzma"
)

// cData is n bytes of text with a random run in the middle.
func cData(n int) []byte {
	rng := rand.New(rand.NewPCG(uint64(n), 5))
	text := []byte("Sphinx of black quartz, judge my vow. ")
	out := make([]byte, n)

	for i := range out {
		if i >= n/2 && i < n/2+n/8 {
			out[i] = byte(rng.Uint32())
		} else {
			out[i] = text[i%len(text)]
		}
	}

	return out
}

// lzma2Of is data as an LZMA2 chunk sequence from the lzma package, whose
// own contract holds that output to the reference decoder.
func lzma2Of(tb testing.TB, data []byte) []byte {
	tb.Helper()

	var buf bytes.Buffer

	w, err := lzma.NewWriter2(&buf)
	if err != nil {
		tb.Fatal(err)
	}

	if _, err = w.Write(data); err != nil {
		tb.Fatal(err)
	}

	if err = w.Close(); err != nil {
		tb.Fatal(err)
	}

	return buf.Bytes()
}

// refBlocks cuts data into blocks of at most size bytes, one empty block
// for no data; a size of zero is one block holding all of it.
func refBlocks(tb testing.TB, data []byte, size int) []refBlock {
	tb.Helper()

	if size <= 0 {
		return []refBlock{{data: data, lzma2: lzma2Of(tb, data)}}
	}

	var blocks []refBlock

	for pos := 0; pos < len(data) || len(blocks) == 0; pos += size {
		end := min(pos+size, len(data))
		blocks = append(blocks, refBlock{data: data[pos:end], lzma2: lzma2Of(tb, data[pos:end])})
	}

	return blocks
}

// checks are the check types by name, as the writer takes them and as the
// stream flags carry them.
func checks() map[string]struct {
	check xz.Check
	flags byte
} {
	return map[string]struct {
		check xz.Check
		flags byte
	}{
		"none":   {xz.CheckNone, flagNone},
		"crc32":  {xz.CheckCRC32, flagCRC32},
		"crc64":  {xz.CheckCRC64, flagCRC64},
		"sha256": {xz.CheckSHA256, flagSHA256},
	}
}

// both decodes data through the sequential and the parallel reader and
// returns each verdict.
func both(data []byte) (sequential, parallel verdict) {
	r, err := xz.NewReader(bytes.NewReader(data))
	if err != nil {
		sequential = verdict{err: err}
	} else {
		out, rerr := io.ReadAll(r)
		sequential = verdict{data: out, err: rerr}
	}

	pr, err := xz.NewReader(bytes.NewReader(data), xz.WithWorkers(4))
	if err != nil {
		return sequential, verdict{err: err}
	}

	out, err := io.ReadAll(pr)
	parallel = verdict{data: out, err: err}

	_ = pr.Close()

	return sequential, parallel
}

// verdict is what a decoder made of a file: the bytes, or the failure.
type verdict struct {
	data []byte
	err  error
}

// TestContractWriter: the writer's files parse under the reference, with
// the check type asked for, the sizes in every block header, and as many
// blocks as the block size cuts.
func TestContractWriter(t *testing.T) {
	t.Parallel()

	for _, n := range []int{0, 1, 5000, 70000} {
		data := cData(n)

		for cname, check := range checks() {
			for _, blockSize := range []int64{0, 1024, 65536} {
				var buf bytes.Buffer

				opts := []xz.Option{xz.WithCheck(check.check)}
				if blockSize > 0 {
					opts = append(opts, xz.WithBlockSize(blockSize))
				}

				w, err := xz.NewWriter(&buf, opts...)
				if err != nil {
					t.Fatal(err)
				}

				if _, err = w.Write(data); err != nil {
					t.Fatal(err)
				}

				if err = w.Close(); err != nil {
					t.Fatal(err)
				}

				file := buf.Bytes()

				got, err := refParse(file)
				if err != nil || !bytes.Equal(got, data) {
					t.Fatalf("len %d, %s, block %d: the reference: %d bytes, %v", n, cname, blockSize, len(got), err)
				}

				if file[7] != check.flags {
					t.Fatalf("len %d, %s: the stream flags say check %#x", n, cname, file[7])
				}

				// A block begins with its first byte: none for no data,
				// one for any without a block size.
				want := min(n, 1)
				if blockSize > 0 {
					want = (n + int(blockSize) - 1) / int(blockSize)
				}

				if blocks := refCountBlocks(file); blocks != want {
					t.Fatalf("len %d, %s, block %d: %d blocks, want %d", n, cname, blockSize, blocks, want)
				}
			}
		}
	}
}

// TestContractWriterEmptyInput: "a writer given no data writes no block,
// the empty stream xz writes": the header, an index of no records and the
// footer, 32 bytes, which is the reference's stream of no blocks byte for
// byte, whatever the check, the block size and the workers, and whether
// nothing was written or only writes of nothing.
func TestContractWriterEmptyInput(t *testing.T) {
	t.Parallel()

	for cname, check := range checks() {
		want := refStream(refOptions{check: check.flags}, nil)
		if len(want) != 32 {
			t.Fatalf("%s: the reference's empty stream is %d bytes", cname, len(want))
		}

		for oname, opts := range map[string][]xz.Option{
			"no option":    nil,
			"a block size": {xz.WithBlockSize(1000)},
			"workers":      {xz.WithWorkers(2)},
		} {
			opts = append([]xz.Option{xz.WithCheck(check.check)}, opts...)

			for wname, pieces := range map[string][][]byte{
				"nothing written":   nil,
				"writes of nothing": {nil, {}, {}},
			} {
				if file := writeAll(t, opts, pieces...); !bytes.Equal(file, want) {
					t.Errorf("%s, %s, %s: %d bytes, not the reference's empty stream", cname, oname, wname, len(file))
				}
			}
		}
	}
}

// errNoRoom is what a countingWriter out of room fails with here.
var errNoRoom = errors.New("no room left")

// TestContractWriterCloseKeepsItsFailure: "a second Close writes nothing and
// returns an error matching ErrClosed, or the error the first one failed
// with". An underlying writer with room for the stream header and not for
// the index and the footer that end an empty stream fails Close wherever
// its room ends; a second Close and a Write return that failure, and
// nothing more reaches it.
func TestContractWriterCloseKeepsItsFailure(t *testing.T) {
	t.Parallel()

	for wname, workers := range map[string][]xz.Option{"no workers": nil, "workers": {xz.WithWorkers(2)}} {
		for room := 12; room < 32; room++ {
			out := &countingWriter{limit: room, fail: errNoRoom}

			w, err := xz.NewWriter(out, workers...)
			if err != nil {
				t.Fatalf("%s, room for %d bytes: NewWriter: %v", wname, room, err)
			}

			if err = w.Close(); !errors.Is(err, errNoRoom) {
				t.Fatalf("%s, room for %d bytes: Close: %v, want the writer's error", wname, room, err)
			}

			written := out.buf.Len()

			if err = w.Close(); !errors.Is(err, errNoRoom) {
				t.Errorf("%s, room for %d bytes: a second Close: %v, want the first one's failure", wname, room, err)
			}

			if n, werr := w.Write([]byte("more")); n != 0 || !errors.Is(werr, errNoRoom) {
				t.Errorf("%s, room for %d bytes: Write after the failed Close: %d, %v", wname, room, n, werr)
			}

			if out.buf.Len() != written {
				t.Errorf(
					"%s, room for %d bytes: %d bytes written after the failed Close",
					wname, room, out.buf.Len()-written,
				)
			}
		}
	}
}

// refCountBlocks counts a one-stream file's blocks by its index.
func refCountBlocks(file []byte) int {
	// The footer's backward size locates the index; its count follows the
	// indicator byte.
	backward := int(
		uint32(
			file[len(file)-8],
		) | uint32(
			file[len(file)-7],
		)<<8 | uint32(
			file[len(file)-6],
		)<<16 | uint32(
			file[len(file)-5],
		)<<24,
	)
	indexStart := len(file) - 12 - (backward+1)*4
	p := &refParser{data: file, pos: indexStart + 1}

	count, err := p.vli()
	if err != nil {
		return -1
	}

	return int(count)
}

// TestContractReaders: both readers decode every reference file to its
// data: every check type, sizes present and absent, one block, several
// and an empty one, several streams with and without padding.
func TestContractReaders(t *testing.T) {
	t.Parallel()

	data := cData(30000)

	for cname, check := range checks() {
		for _, sizes := range []bool{false, true} {
			o := refOptions{check: check.flags, sizes: sizes, dictCode: 35}

			files := map[string][]byte{
				"one block": refStream(o, refBlocks(t, data, 0)),
				"blocks":    refStream(o, refBlocks(t, data, 7000)),
				"empty":     refStream(o, refBlocks(t, []byte{}, 0)),
				"no blocks": refStream(o, nil),
				"streams": refFile(
					0,
					refStream(o, refBlocks(t, data[:10000], 0)),
					refStream(o, refBlocks(t, data[10000:], 3000)),
				),
				"padded": refFile(
					8,
					refStream(o, refBlocks(t, data[:10000], 0)),
					refStream(o, refBlocks(t, data[10000:], 0)),
				),
				"empty between": refFile(
					4,
					refStream(o, refBlocks(t, data[:10000], 0)),
					refStream(o, nil),
					refStream(o, refBlocks(t, data[10000:], 0)),
				),
			}

			for fname, file := range files {
				want, err := refParse(file)
				if err != nil {
					t.Fatalf("%s, sizes %v, %s: the reference refuses its own file: %v", cname, sizes, fname, err)
				}

				sequential, parallel := both(file)
				if sequential.err != nil || !bytes.Equal(sequential.data, want) {
					t.Fatalf(
						"%s, sizes %v, %s: sequential: %d bytes, %v",
						cname,
						sizes,
						fname,
						len(sequential.data),
						sequential.err,
					)
				}

				if parallel.err != nil || !bytes.Equal(parallel.data, want) {
					t.Fatalf(
						"%s, sizes %v, %s: parallel: %d bytes, %v",
						cname,
						sizes,
						fname,
						len(parallel.data),
						parallel.err,
					)
				}
			}
		}
	}
}

// classify requires a reader's verdict to follow the reference's: where
// the reference parses, the same bytes; where it refuses, a refusal that
// matches one of the package's sentinels.
func classify(t *testing.T, what string, ref, got verdict) {
	t.Helper()

	if ref.err == nil {
		if got.err != nil || !bytes.Equal(got.data, ref.data) {
			t.Fatalf(
				"%s: the reference parses %d bytes; the reader: %d bytes, %v",
				what,
				len(ref.data),
				len(got.data),
				got.err,
			)
		}

		return
	}

	switch {
	case got.err == nil:
		t.Fatalf("%s: the reference refuses (%v); the reader decodes %d bytes", what, ref.err, len(got.data))
	case errors.Is(got.err, xz.ErrCorrupt),
		errors.Is(got.err, xz.ErrUnsupported),
		errors.Is(got.err, io.ErrUnexpectedEOF):
	default:
		t.Fatalf("%s: the reader's error matches no sentinel: %v", what, got.err)
	}
}

// TestContractMalformed: on every byte flip, every byte zeroed and every
// truncation of a small corpus of reference files, both readers follow the
// reference's verdict. A zeroed byte is a size field claiming nothing where
// a flip only claims more.
func TestContractMalformed(t *testing.T) {
	t.Parallel()

	data := cData(600)

	files := map[string][]byte{
		"crc32 sizes":  refStream(refOptions{check: flagCRC32, sizes: true, dictCode: 20}, refBlocks(t, data, 250)),
		"crc64":        refStream(refOptions{check: flagCRC64, dictCode: 20}, refBlocks(t, data, 0)),
		"sha256 empty": refStream(refOptions{check: flagSHA256, sizes: true, dictCode: 20}, refBlocks(t, []byte{}, 0)),
		"no blocks":    refStream(refOptions{check: flagCRC32, sizes: true, dictCode: 20}, nil),
		"none streams": refFile(
			4,
			refStream(refOptions{check: flagNone, dictCode: 20}, refBlocks(t, data[:300], 0)),
			refStream(refOptions{check: flagNone, sizes: true, dictCode: 20}, refBlocks(t, data[300:], 0)),
		),
		// Streams with blocks to decode at once on either side of an empty
		// one: a reader that finds the streams from the end of the file
		// still answers for the first.
		"streams of blocks": refFile(
			0,
			refStream(refOptions{check: flagCRC32, dictCode: 20}, refBlocks(t, data[:120], 60)),
			refStream(refOptions{check: flagCRC32, dictCode: 20}, nil),
			refStream(refOptions{check: flagCRC64, sizes: true, dictCode: 20}, refBlocks(t, data[300:420], 60)),
		),
	}

	for fname, file := range files {
		bad := make([]byte, len(file))

		for i := range file {
			for _, mask := range []byte{0x01, 0x80, 0xff, file[i]} {
				copy(bad, file)
				bad[i] ^= mask

				ref, err := refParse(bad)
				sequential, parallel := both(bad)
				what := fname + ": byte " + strconv.Itoa(i) + " ^ " + strconv.Itoa(int(mask))
				classify(t, what+", sequential", verdict{ref, err}, sequential)
				classify(t, what+", parallel", verdict{ref, err}, parallel)
			}
		}

		for n := range file {
			ref, err := refParse(file[:n])
			sequential, parallel := both(file[:n])
			what := fname + ": cut at " + strconv.Itoa(n)
			classify(t, what+", sequential", verdict{ref, err}, sequential)
			classify(t, what+", parallel", verdict{ref, err}, parallel)
		}
	}
}

// rawBlock is data as one uncompressed LZMA2 chunk, so the block's size is
// the data's plus a fixed four: every residue of the unpadded size modulo
// four is one data length away.
func rawBlock(data []byte) refBlock {
	lzma2 := []byte{0x01, byte((len(data) - 1) >> 8), byte(len(data) - 1)}
	lzma2 = append(lzma2, data...)

	return refBlock{data: data, lzma2: append(lzma2, 0x00)}
}

// TestContractWriterRefusesBeforeWriting: an option out of range is the
// constructor's error, with or without workers, and the constructor has
// then written nothing, the dictionary and the properties LZMA2 cannot take
// included.
func TestContractWriterRefusesBeforeWriting(t *testing.T) {
	t.Parallel()

	for name, opt := range map[string]xz.Option{
		"a dictionary below the smallest": xz.WithDictSize(lzma.MinDictSize - 1),
		"no dictionary":                   xz.WithDictSize(0),
		"a negative dictionary":           xz.WithDictSize(-1),
		"lc and lp above four":            xz.WithProperties(3, 2, 2),
		"lc above eight":                  xz.WithProperties(9, 0, 2),
		"pb above four":                   xz.WithProperties(3, 0, 5),
		"a negative lc":                   xz.WithProperties(-1, 0, 2),
		"a negative lp":                   xz.WithProperties(3, -1, 2),
		"a negative pb":                   xz.WithProperties(3, 0, -1),
		"a negative block size":           xz.WithBlockSize(-1),
		"a block size of zero":            xz.WithBlockSize(0),
		"an unknown check":                xz.WithCheck(xz.Check(9)),
		"a delta distance of zero":        xz.WithFilters(xz.Filter{ID: xz.Delta}),
	} {
		for wname, workers := range map[string][]xz.Option{"no workers": nil, "workers": {xz.WithWorkers(2)}} {
			var out bytes.Buffer

			w, err := xz.NewWriter(&out, append([]xz.Option{opt}, workers...)...)
			if err == nil || w != nil {
				t.Errorf("%s, %s: NewWriter returned a writer and %v", name, wname, err)
			}

			if out.Len() != 0 {
				t.Errorf("%s, %s: %d bytes written before the refusal", name, wname, out.Len())
			}
		}
	}

	// The largest dictionary is taken and one byte more is not. With
	// workers no encoder is built before a block is, so neither allocates
	// it. An int holds these sizes where it is 64 bits wide, and the
	// conversion is of a variable so that this compiles where it is not.
	if largest := int64(lzma.MaxDictSize); math.MaxInt > lzma.MaxDictSize {
		var out bytes.Buffer

		if _, err := xz.NewWriter(&out, xz.WithDictSize(int(largest)), xz.WithWorkers(2)); err != nil {
			t.Errorf("the largest dictionary: %v", err)
		}

		out.Reset()

		w, err := xz.NewWriter(&out, xz.WithDictSize(int(largest+1)), xz.WithWorkers(2))
		if err == nil || w != nil || out.Len() != 0 {
			t.Errorf("a dictionary above the largest: a writer and %v, %d bytes written", err, out.Len())
		}
	}

	// The bounds themselves are taken.
	for name, opt := range map[string]xz.Option{
		"the smallest dictionary": xz.WithDictSize(lzma.MinDictSize),
		"lc four, lp none":        xz.WithProperties(4, 0, 4),
		"lc none, lp four":        xz.WithProperties(0, 4, 0),
	} {
		data := cData(3000)

		file := writeAll(t, []xz.Option{opt}, data)
		if got, err := refParse(file); err != nil || !bytes.Equal(got, data) {
			t.Errorf("%s: the reference reads %d bytes, %v", name, len(got), err)
		}
	}

	// So are the block sizes at both ends, with or without workers: a block
	// of one byte, which seven bytes fill seven times, and the largest
	// int64, where an int holds it, which no data fills.
	for wname, workers := range map[string][]xz.Option{"no workers": nil, "workers": {xz.WithWorkers(2)}} {
		sizes := map[int64]int{1: 7}
		if math.MaxInt == math.MaxInt64 {
			sizes[math.MaxInt64] = 1
		}

		for size, blocks := range sizes {
			data := cData(7)

			file := writeAll(t, append([]xz.Option{xz.WithBlockSize(size)}, workers...), data)
			if got, err := refParse(file); err != nil || !bytes.Equal(got, data) {
				t.Errorf("a block size of %d, %s: the reference reads %d bytes, %v", size, wname, len(got), err)
			}

			if n := refCountBlocks(file); n != blocks {
				t.Errorf("a block size of %d, %s: %d blocks, want %d", size, wname, n, blocks)
			}
		}
	}
}

// TestContractWriterDefaults: a writer given no option is the writer given
// each default the options document: WithDictSize "default 8 MiB",
// WithProperties "default 3, 0 and 2, what xz uses", WithCheck "default
// CRC64" and "CheckDefault is CRC64", WithBlockSize "default: one block",
// WithWorkers "default 1, no concurrency". Another value of each is another
// file, so the comparison holds each of them.
func TestContractWriterDefaults(t *testing.T) {
	t.Parallel()

	data := cData(5000)
	want := writeAll(t, nil, data)

	for name, opt := range map[string]xz.Option{
		"WithDictSize(8 MiB)":          xz.WithDictSize(8 << 20),
		"WithProperties(3, 0, 2)":      xz.WithProperties(3, 0, 2),
		"WithCheck(CheckCRC64)":        xz.WithCheck(xz.CheckCRC64),
		"WithCheck(CheckDefault)":      xz.WithCheck(xz.CheckDefault),
		"WithBlockSize(math.MaxInt64)": xz.WithBlockSize(math.MaxInt64),
		"WithWorkers(1)":               xz.WithWorkers(1),
	} {
		if got := writeAll(t, []xz.Option{opt}, data); !bytes.Equal(got, want) {
			t.Errorf("%s: a file of %d bytes, not the %d of a writer given no option", name, len(got), len(want))
		}
	}

	for name, opt := range map[string]xz.Option{
		"WithDictSize(4 MiB)":     xz.WithDictSize(4 << 20),
		"WithProperties(4, 0, 2)": xz.WithProperties(4, 0, 2),
		"WithProperties(3, 1, 2)": xz.WithProperties(3, 1, 2),
		"WithProperties(3, 0, 3)": xz.WithProperties(3, 0, 3),
		"WithCheck(CheckCRC32)":   xz.WithCheck(xz.CheckCRC32),
		"WithBlockSize(1000)":     xz.WithBlockSize(1000),
	} {
		if got := writeAll(t, []xz.Option{opt}, data); bytes.Equal(got, want) {
			t.Errorf("%s: the file of a writer given no option", name)
		}
	}
}

// TestContractOptionScope: "each option names the constructor it applies
// to; a constructor handed the other's option returns an error", whichever
// option it is, alone or after one the constructor takes, with a value in
// its range so that the refusal is of the option; and "an option a
// constructor refuses matches none of" the sentinels. A writer refused has
// written nothing. WithWorkers is the one option both take.
func TestContractOptionScope(t *testing.T) {
	t.Parallel()

	file := refStream(refOptions{check: flagCRC64, dictCode: 20}, refBlocks(t, cData(300), 0))

	refused := func(name string, err error) {
		t.Helper()

		if err == nil {
			t.Errorf("%s: accepted", name)
		}

		for _, sentinel := range []error{xz.ErrCorrupt, xz.ErrUnsupported, xz.ErrClosed} {
			if errors.Is(err, sentinel) {
				t.Errorf("%s: %v matches %v", name, err, sentinel)
			}
		}
	}

	for name, opt := range map[string]xz.Option{
		"WithMaxDictSize":  xz.WithMaxDictSize(1 << 20),
		"WithSingleStream": xz.WithSingleStream(),
	} {
		for before, opts := range map[string][]xz.Option{"alone": {opt}, "after WithWorkers": {xz.WithWorkers(2), opt}} {
			var out bytes.Buffer

			w, err := xz.NewWriter(&out, opts...)
			refused("NewWriter, "+name+", "+before, err)

			if w != nil || out.Len() != 0 {
				t.Errorf("NewWriter, %s, %s: a writer %v, %d bytes written", name, before, w != nil, out.Len())
			}
		}
	}

	for name, opt := range map[string]xz.Option{
		"WithDictSize":   xz.WithDictSize(1 << 20),
		"WithProperties": xz.WithProperties(3, 0, 2),
		"WithBlockSize":  xz.WithBlockSize(1 << 20),
		"WithCheck":      xz.WithCheck(xz.CheckCRC32),
		"WithFilters":    xz.WithFilters(xz.Filter{ID: xz.X86}),
	} {
		for before, opts := range map[string][]xz.Option{"alone": {opt}, "after WithWorkers": {xz.WithWorkers(2), opt}} {
			r, err := xz.NewReader(bytes.NewReader(file), opts...)
			refused("NewReader, "+name+", "+before, err)

			if r != nil {
				t.Errorf("NewReader, %s, %s: a reader beside the error", name, before)
			}
		}
	}

	if _, err := xz.NewWriter(io.Discard, xz.WithWorkers(2)); err != nil {
		t.Errorf("NewWriter, WithWorkers: %v", err)
	}

	r, err := xz.NewReader(bytes.NewReader(file), xz.WithWorkers(2))
	if err != nil {
		t.Fatalf("NewReader, WithWorkers: %v", err)
	}

	if err = r.Close(); err != nil {
		t.Error(err)
	}
}

// TestContractMaxDictSize: "WithMaxDictSize bounds the dictionary a block
// header may ask for: a block asking for more is refused with
// ErrUnsupported", and with that alone. A block asking for the bound
// itself is read: at the smallest bound the option takes, at a size
// between two powers of two, and at the largest, as without the option:
// "the default is no bound below the format's 4 GiB-1". Under a bound one
// byte below what the block asks for, the file is refused, with workers as
// without.
func TestContractMaxDictSize(t *testing.T) {
	t.Parallel()

	data := cData(3000)

	sizes := map[byte]int64{0: lzma.MinDictSize, 1: 6 << 10, 20: 4 << 20}
	// The dictionary grows as the block decodes and these blocks decode to
	// little; the size itself is one an int must hold.
	if math.MaxInt > lzma.MaxDictSize {
		sizes[40] = lzma.MaxDictSize
	}

	for code, size := range sizes {
		file := refStream(refOptions{check: flagCRC32, dictCode: code}, refBlocks(t, data, 1000))

		read := func(opts ...xz.Option) ([]byte, error) {
			r, err := xz.NewReader(bytes.NewReader(file), opts...)
			if err != nil {
				return nil, err
			}

			defer func() { _ = r.Close() }()

			return io.ReadAll(r)
		}

		for wname, workers := range map[string][]xz.Option{"no workers": nil, "workers": {xz.WithWorkers(4)}} {
			got, err := read(append([]xz.Option{xz.WithMaxDictSize(size)}, workers...)...)
			if err != nil || !bytes.Equal(got, data) {
				t.Errorf("a dictionary of %d under a bound of %d, %s: %d bytes, %v", size, size, wname, len(got), err)
			}

			if size == lzma.MaxDictSize {
				if got, err = read(workers...); err != nil || !bytes.Equal(got, data) {
					t.Errorf("a dictionary of %d under no bound, %s: %d bytes, %v", size, wname, len(got), err)
				}
			}

			// A bound under the smallest is not a bound the option takes.
			if size == lzma.MinDictSize {
				continue
			}

			_, err = read(append([]xz.Option{xz.WithMaxDictSize(size - 1)}, workers...)...)
			if !errors.Is(err, xz.ErrUnsupported) || errors.Is(err, xz.ErrCorrupt) {
				t.Errorf("a dictionary of %d under a bound of %d, %s: %v, want an error matching ErrUnsupported alone",
					size, size-1, wname, err)
			}
		}
	}
}

// TestContractFilterIDs: ErrUnsupported is "a stream this package cannot
// decode even though it may be well formed, such as a check or a filter
// the format reserves for later": a filter ID the format has given to no
// filter yet, the largest of them 2^62-1. From 2^62 on the format keeps the
// IDs out of its files, and a block header naming one is not a valid xz
// stream: ErrCorrupt. Each stands before LZMA2, without properties, in a
// block header whose CRC-32 holds.
func TestContractFilterIDs(t *testing.T) {
	t.Parallel()

	for id, want := range map[uint64]error{
		0x00:      xz.ErrUnsupported,
		0x02:      xz.ErrUnsupported,
		0x0C:      xz.ErrUnsupported,
		0x20:      xz.ErrUnsupported,
		0x22:      xz.ErrUnsupported,
		1<<62 - 1: xz.ErrUnsupported,
		1 << 62:   xz.ErrCorrupt,
		1<<62 + 1: xz.ErrCorrupt,
		1<<63 - 1: xz.ErrCorrupt,
	} {
		o := refOptions{check: flagCRC32, dictCode: 20, before: [][]byte{append(refVLI(id), 0x00)}}
		file := refStream(o, refBlocks(t, cData(2000), 1000))

		sequential, parallel := both(file)
		for name, got := range map[string]verdict{"sequential": sequential, "parallel": parallel} {
			other := xz.ErrCorrupt
			if errors.Is(want, xz.ErrCorrupt) {
				other = xz.ErrUnsupported
			}

			if !errors.Is(got.err, want) || errors.Is(got.err, other) {
				t.Errorf("filter ID %#x, %s: %v, want an error matching %v alone", id, name, got.err, want)
			}
		}
	}
}

// TestContractWriterKeepsItsFilters: the chain is the one given to
// WithFilters. A caller that reuses its slice afterwards changes nothing in
// a writer made from it: every block of the file has the filters the
// writer was made with.
func TestContractWriterKeepsItsFilters(t *testing.T) {
	t.Parallel()

	data := cData(3000)

	for wname, workers := range map[string][]xz.Option{"no workers": nil, "workers": {xz.WithWorkers(2)}} {
		opts := func(chain []xz.Filter) []xz.Option {
			return append([]xz.Option{xz.WithFilters(chain...), xz.WithBlockSize(1000)}, workers...)
		}

		want := writeAll(t, opts([]xz.Filter{{ID: xz.X86}}), data)

		chain := []xz.Filter{{ID: xz.X86}}

		var out bytes.Buffer

		w, err := xz.NewWriter(&out, opts(chain)...)
		if err != nil {
			t.Fatal(err)
		}

		if _, err = w.Write(data[:1500]); err != nil {
			t.Fatal(err)
		}

		chain[0] = xz.Filter{ID: xz.Delta, Distance: 9}

		if _, err = w.Write(data[1500:]); err != nil {
			t.Fatal(err)
		}

		if err = w.Close(); err != nil {
			t.Fatal(err)
		}

		if !bytes.Equal(out.Bytes(), want) {
			t.Errorf("%s: the file is not the one of the chain the writer was made with", wname)
		}
	}
}

// TestContractZeroOption: "the zero Option sets nothing": a reader and a
// writer given one are the reader and the writer given none.
func TestContractZeroOption(t *testing.T) {
	t.Parallel()

	data := cData(3000)

	want := writeAll(t, nil, data)
	if got := writeAll(t, []xz.Option{{}}, data); !bytes.Equal(got, want) {
		t.Error("a writer given the zero Option writes another file")
	}

	if got := writeAll(t, []xz.Option{{}, xz.WithBlockSize(1000)}, data); !bytes.Equal(got,
		writeAll(t, []xz.Option{xz.WithBlockSize(1000)}, data)) {
		t.Error("the zero Option before another changes what the other does")
	}

	r, err := xz.NewReader(bytes.NewReader(want), xz.Option{})
	if err != nil {
		t.Fatal(err)
	}

	if got, rerr := io.ReadAll(r); rerr != nil || !bytes.Equal(got, data) {
		t.Errorf("a reader given the zero Option: %d bytes, %v", len(got), rerr)
	}

	// Beside an option of the other constructor it is still that option
	// that is refused.
	if _, err = xz.NewReader(bytes.NewReader(want), xz.Option{}, xz.WithBlockSize(1)); err == nil {
		t.Error("NewReader accepted WithBlockSize beside the zero Option")
	}
}

// stalledInput serves the first bytes of a file and then answers every Read
// with no byte and no error, which io.Reader allows and asks callers to
// take as nothing having happened.
type stalledInput struct {
	data []byte
}

func (s *stalledInput) Read(p []byte) (int, error) {
	n := copy(p, s.data)
	s.data = s.data[n:]

	return n, nil
}

// TestContractInputMakingNoProgress: an input that goes on answering with
// no byte and no error ends the reader with io.ErrNoProgress, wherever in
// the file it stalls: in a stream header, a block header, a block, a check,
// the index or the footer, in a reader of every stream and in a reader of
// one.
func TestContractInputMakingNoProgress(t *testing.T) {
	t.Parallel()

	file := refStream(refOptions{check: flagCRC64, dictCode: 20}, refBlocks(t, cData(180), 60))

	for name, opts := range map[string][]xz.Option{
		"every stream":        nil,
		"one stream":          {xz.WithSingleStream()},
		"workers on a stream": {xz.WithWorkers(4)},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			done := make(chan struct{})

			go func() {
				defer close(done)

				for served := range file {
					err := func() error {
						r, err := xz.NewReader(&stalledInput{data: file[:served]}, opts...)
						if err != nil {
							return err
						}

						_, err = io.Copy(io.Discard, r)

						return err
					}()
					if !errors.Is(err, io.ErrNoProgress) {
						t.Errorf("stalled after %d of %d bytes: %v, want io.ErrNoProgress", served, len(file), err)
					}
				}
			}()

			select {
			case <-done:
			case <-time.After(30 * time.Second):
				t.Fatal("a reader is still asking")
			}
		})
	}
}

// TestContractAlignment: blocks whose unpadded size takes every residue
// modulo four, alone and as the last of several, with and without a check,
// decode under both readers; the one that ends exactly where the index
// starts is as valid as the one that needs three bytes of padding.
func TestContractAlignment(t *testing.T) {
	t.Parallel()

	data := cData(16)

	for cname, check := range checks() {
		for n := 1; n <= 8; n++ {
			o := refOptions{check: check.flags, dictCode: 20}
			files := map[string][]byte{
				"alone": refStream(o, []refBlock{rawBlock(data[:n])}),
				"last":  refStream(o, []refBlock{rawBlock(data[:5]), rawBlock(data[5 : 5+n])}),
			}

			for fname, file := range files {
				want, err := refParse(file)
				if err != nil {
					t.Fatalf("%s, %d bytes, %s: the reference refuses its own file: %v", cname, n, fname, err)
				}

				sequential, parallel := both(file)
				if sequential.err != nil || !bytes.Equal(sequential.data, want) {
					t.Fatalf("%s, %d bytes, %s: sequential: %v", cname, n, fname, sequential.err)
				}

				if parallel.err != nil || !bytes.Equal(parallel.data, want) {
					t.Fatalf("%s, %d bytes, %s: parallel: %v", cname, n, fname, parallel.err)
				}
			}
		}
	}
}

// TestContractLongPadding: stream padding longer than any read buffer,
// between streams and after the last, is still padding.
func TestContractLongPadding(t *testing.T) {
	t.Parallel()

	data := cData(2000)
	o := refOptions{check: flagCRC32, dictCode: 20}

	for _, padding := range []int{4, 40 << 10, 70 << 10} {
		file := refFile(padding, refStream(o, refBlocks(t, data[:1000], 0)), refStream(o, refBlocks(t, data[1000:], 0)))
		file = append(file, make([]byte, padding)...)

		want, err := refParse(file)
		if err != nil {
			t.Fatalf("padding %d: the reference refuses its own file: %v", padding, err)
		}

		sequential, parallel := both(file)
		if sequential.err != nil || !bytes.Equal(sequential.data, want) {
			t.Fatalf("padding %d: sequential: %v", padding, sequential.err)
		}

		if parallel.err != nil || !bytes.Equal(parallel.data, want) {
			t.Fatalf("padding %d: parallel: %v", padding, parallel.err)
		}
	}
}

// miscounter is a writer whose nth Write breaks io.Writer's contract with
// no error, or the first one after it that is given anything: by delta
// below zero it takes that many bytes fewer than it was given and says so,
// above zero it takes them all and reports more.
type miscounter struct {
	calls, at, delta int
	hit              bool
}

func (m *miscounter) Write(p []byte) (int, error) {
	m.calls++
	// An empty write has no count to get wrong.
	if m.calls >= m.at && !m.hit && len(p) > 0 {
		m.hit = true

		return len(p) + m.delta, nil
	}

	return len(p), nil
}

// TestContractWriterHoldsItsWriterToItsCount: the stream goes out in many
// writes and the writer counts on each having gone out whole. An underlying
// writer that takes less than it was given without an error, at any one of
// its calls, is io.ErrShortWrite from the Write or Close that meets it, or
// with workers a later one; one that reports more than it was given is an
// error too. Neither is a file reported as written, and neither is a panic.
func TestContractWriterHoldsItsWriterToItsCount(t *testing.T) {
	t.Parallel()

	data := cData(3000)

	for wname, workers := range map[string][]xz.Option{"no workers": nil, "workers": {xz.WithWorkers(2)}} {
		for _, delta := range []int{-1, 3} {
			var calls int

			for at := 1; ; at++ {
				m := &miscounter{at: at, delta: delta}

				err := func() error {
					w, err := xz.NewWriter(m, append([]xz.Option{xz.WithBlockSize(1000)}, workers...)...)
					if err != nil {
						return err
					}

					if _, err = w.Write(data); err != nil {
						return err
					}

					return w.Close()
				}()

				if !m.hit {
					// The file is written in fewer calls than that.
					calls = at - 1

					break
				}

				if delta < 0 && !errors.Is(err, io.ErrShortWrite) {
					t.Errorf("%s, call %d a byte short: %v, want io.ErrShortWrite", wname, at, err)
				}

				if delta > 0 && err == nil {
					t.Errorf("%s, call %d counting %d too many: no error", wname, at, delta)
				}
			}

			if calls < 5 {
				t.Errorf("%s: the file went out in %d writes, too few to say anything", wname, calls)
			}
		}
	}
}

// countingWriter accepts everything up to its limit, then behaves as its
// mode says: accepts nothing without an error, or fails.
type countingWriter struct {
	buf   bytes.Buffer
	limit int
	fail  error
	stuck int // calls that took nothing
}

func (w *countingWriter) Write(p []byte) (int, error) {
	if w.buf.Len() >= w.limit {
		w.stuck++

		return 0, w.fail
	}

	k := min(len(p), w.limit-w.buf.Len())
	w.buf.Write(p[:k])

	if k < len(p) {
		return k, w.fail
	}

	return k, nil
}

// TestContractWriteTo: the parallel reader's WriteTo delivers the
// reference's bytes and counts them; after it, a Read is at the end and a
// second WriteTo writes nothing and succeeds, as io.Copy expects of a drained
// reader. A writer that fails ends it with that error and the count of
// bytes the writer took; one that takes nothing without an error ends it
// with io.ErrShortWrite on the second call, not after a spin.
func TestContractWriteTo(t *testing.T) {
	t.Parallel()

	data := cData(40000)
	file := refStream(refOptions{check: flagCRC64, dictCode: 20}, refBlocks(t, data, 9000))

	want, err := refParse(file)
	if err != nil {
		t.Fatal(err)
	}

	errSink := errors.New("sink")

	for _, tc := range []struct {
		name  string
		limit int
		fail  error
		want  error
	}{
		{"whole", len(want), nil, nil},
		{"failing", 12345, errSink, errSink},
		{"stuck", 12345, nil, io.ErrShortWrite},
	} {
		pr, err := xz.NewReader(bytes.NewReader(file), xz.WithWorkers(4))
		if err != nil {
			t.Fatal(err)
		}

		w := &countingWriter{limit: tc.limit, fail: tc.fail}

		n, err := pr.WriteTo(w)
		if !errors.Is(err, tc.want) || n != int64(w.buf.Len()) || !bytes.HasPrefix(want, w.buf.Bytes()) {
			t.Fatalf("%s: WriteTo: %d, %v; the writer took %d bytes", tc.name, n, err, w.buf.Len())
		}

		if tc.want == nil {
			if k, err := pr.Read(make([]byte, 1)); k != 0 || !errors.Is(err, io.EOF) {
				t.Fatalf("%s: after WriteTo, Read: %d, %v", tc.name, k, err)
			}

			if n, err := pr.WriteTo(w); n != 0 || err != nil {
				t.Fatalf("%s: a second WriteTo: %d, %v", tc.name, n, err)
			}
		}

		if errors.Is(tc.want, io.ErrShortWrite) && w.stuck > 2 {
			t.Fatalf("%s: the stuck writer was asked %d times after taking nothing", tc.name, w.stuck)
		}

		_ = pr.Close()
	}
}

// TestContractReservedCheck: "input this package cannot handle matches
// ErrUnsupported". The twelve check IDs the format reserves, in a stream
// that is otherwise whole and under valid CRCs, are that: the stream is
// well formed. A bit set in the half of the byte the format keeps for
// itself is ErrCorrupt, and so is a footer naming another check than the
// header, a reserved one included. ValidHeader, which "checks whether data
// is a correct xz file header", follows: a header with a reserved check is
// one, a header with a reserved bit is not.
func TestContractReservedCheck(t *testing.T) {
	t.Parallel()

	for id := range byte(16) {
		switch id {
		case flagNone, flagCRC32, flagCRC64, flagSHA256:
			continue
		}

		file := refStream(refOptions{check: id, dictCode: 20}, nil)

		sequential, parallel := both(file)
		for name, got := range map[string]verdict{"sequential": sequential, "parallel": parallel} {
			if !errors.Is(got.err, xz.ErrUnsupported) || errors.Is(got.err, xz.ErrCorrupt) {
				t.Errorf("check %#x, %s: %v, want an error matching ErrUnsupported alone", id, name, got.err)
			}
		}

		if !xz.ValidHeader(file[:xz.HeaderLen]) {
			t.Errorf("check %#x: ValidHeader refuses a correct header", id)
		}
	}

	for _, flags := range []byte{0x10, 0x14, 0x80, 0xff} {
		file := refStream(refOptions{check: flags, dictCode: 20}, nil)

		sequential, parallel := both(file)
		for name, got := range map[string]verdict{"sequential": sequential, "parallel": parallel} {
			if !errors.Is(got.err, xz.ErrCorrupt) {
				t.Errorf("stream flags %#x, %s: %v, want an error matching ErrCorrupt", flags, name, got.err)
			}
		}

		if xz.ValidHeader(file[:xz.HeaderLen]) {
			t.Errorf("stream flags %#x: ValidHeader accepts a header with a reserved bit", flags)
		}
	}

	// The footer is its CRC-32, the backward size, the two bytes of the
	// stream flags and the magic: a reserved check in it, under a CRC
	// recomputed, in a stream whose header says CRC-32.
	file := refStream(refOptions{check: flagCRC32, dictCode: 20}, refBlocks(t, cData(300), 0))
	footer := file[len(file)-12:]
	footer[9] = 0x02
	binary.LittleEndian.PutUint32(footer, crc32.ChecksumIEEE(footer[4:10]))

	sequential, parallel := both(file)
	for name, got := range map[string]verdict{"sequential": sequential, "parallel": parallel} {
		if !errors.Is(got.err, xz.ErrCorrupt) {
			t.Errorf("a footer naming another check, %s: %v, want an error matching ErrCorrupt", name, got.err)
		}
	}
}

// seeker is a file whose nth Seek fails.
type seeker struct {
	*bytes.Reader

	calls, failAt int
}

var errSeek = errors.New("the seek failed")

func (s *seeker) Seek(offset int64, whence int) (int64, error) {
	s.calls++
	if s.calls == s.failAt {
		return 0, errSeek
	}

	return s.Reader.Seek(offset, whence)
}

// TestContractSeekFailure: "an I/O error from the underlying reader is
// passed through untouched". A reader with workers asks a seekable input
// for its position and its size, then puts the position back. An input that
// cannot say either is read in order, from where it stands; one that cannot
// be put back has lost its position, and that is its error, not a file cut
// short.
func TestContractSeekFailure(t *testing.T) {
	t.Parallel()

	data := cData(5000)
	file := refStream(refOptions{check: flagCRC64, dictCode: 20}, refBlocks(t, data, 1000))

	for failAt := 1; failAt <= 2; failAt++ {
		r, err := xz.NewReader(&seeker{Reader: bytes.NewReader(file), failAt: failAt}, xz.WithWorkers(2))
		if err != nil {
			t.Fatalf("Seek %d fails: NewReader: %v", failAt, err)
		}

		if got, rerr := io.ReadAll(r); rerr != nil || !bytes.Equal(got, data) {
			t.Errorf("Seek %d fails: %d bytes, %v", failAt, len(got), rerr)
		}
	}

	//nolint:errorlint // the same error, untouched
	if _, err := xz.NewReader(&seeker{Reader: bytes.NewReader(file), failAt: 3}, xz.WithWorkers(2)); err != errSeek {
		t.Errorf("the Seek that puts the position back fails: %v, want the input's error", err)
	}
}

// class is what a caller can tell of an error: nothing, one of the three
// kinds a file is refused as, or something else.
func class(err error) string {
	switch {
	case err == nil:
		return "read"
	case errors.Is(err, xz.ErrCorrupt):
		return "corrupt"
	case errors.Is(err, xz.ErrUnsupported):
		return "unsupported"
	case errors.Is(err, io.ErrUnexpectedEOF):
		return "cut short"
	}

	return err.Error()
}

// TestContractWorkersChangeNoVerdict: "workers change how fast a file is
// read and what it costs in memory, not the data, nor what a file is
// refused as". A file of three blocks cut after each of its bytes, with
// each of its bytes flipped, and with bytes or padding after it, is refused
// as the same kind of thing with workers and without, or read to the same
// data; and so is a file read with WithSingleStream, and one whose index
// ends where its CRC-32 should begin, under a footer that counts it so.
// The one difference is
// the documented one: a flipped size that makes a block claim more than the
// file holds is a file cut short to a reader in order, which cannot know
// where the file ends, and corrupt to one that does.
func TestContractWorkersChangeNoVerdict(t *testing.T) {
	t.Parallel()

	data := cData(3000)
	file := refStream(refOptions{check: flagCRC32, dictCode: 20}, refBlocks(t, data, 1000))

	files := map[string][]byte{
		"whole":                 file,
		"a byte after":          append(bytes.Clone(file), 1),
		"three bytes after":     append(bytes.Clone(file), 1, 2, 3),
		"four bytes after":      append(bytes.Clone(file), 1, 2, 3, 4),
		"padding after":         append(bytes.Clone(file), 0, 0, 0, 0),
		"padding not of four":   append(bytes.Clone(file), 0, 0),
		"twice":                 append(bytes.Clone(file), file...),
		"twice, the second cut": append(bytes.Clone(file), file[:len(file)/2]...),
		"the index without its CRC-32, as the footer counts it": withoutIndexCRC(file),
	}

	for cut := range file {
		files["cut after "+strconv.Itoa(cut)+" bytes"] = file[:cut]

		flipped := bytes.Clone(file)
		flipped[cut] ^= 0x20
		files["byte "+strconv.Itoa(cut)+" flipped"] = flipped
	}

	for _, single := range []bool{false, true} {
		var opts []xz.Option
		if single {
			opts = append(opts, xz.WithSingleStream())
		}

		for name, f := range files {
			read := func(more ...xz.Option) verdict {
				r, err := xz.NewReader(bytes.NewReader(f), append(more, opts...)...)
				if err != nil {
					return verdict{err: err}
				}

				defer func() { _ = r.Close() }()

				out, err := io.ReadAll(r)

				return verdict{data: out, err: err}
			}

			without, with := read(), read(xz.WithWorkers(4))

			a, b := class(without.err), class(with.err)
			beyond := strings.HasSuffix(name, " flipped") && a == "cut short" && b == "corrupt"

			if a != b && !beyond {
				t.Errorf("%s, single stream %v: %s without workers, %s with", name, single, a, b)
			}

			if without.err == nil && !bytes.Equal(without.data, with.data) {
				t.Errorf("%s, single stream %v: the data differ", name, single)
			}
		}
	}

	// Which reader read a file shows in that one difference. A file of one
	// block has nothing to decode at once and is read in order, where the
	// difference cannot arise; a file of two is read by offset, where it
	// does.
	for blocks, byOffset := range map[int]bool{1: false, 2: true} {
		f := refStream(refOptions{check: flagCRC32, dictCode: 20}, refBlocks(t, data[:blocks*1000], 1000))
		differs := false

		for i := range f {
			flipped := bytes.Clone(f)
			flipped[i] ^= 0x20

			verdicts := [2]string{}

			for j, opts := range [][]xz.Option{nil, {xz.WithWorkers(4)}} {
				r, err := xz.NewReader(bytes.NewReader(flipped), opts...)
				if err == nil {
					_, err = io.Copy(io.Discard, r)
					_ = r.Close()
				}

				verdicts[j] = class(err)
			}

			switch {
			case verdicts[0] == verdicts[1]:
			case verdicts[0] == "cut short" && verdicts[1] == "corrupt":
				differs = true
			default:
				t.Errorf("%d blocks, byte %d flipped: %s without workers, %s with", blocks, i, verdicts[0], verdicts[1])
			}
		}

		if differs != byOffset {
			t.Errorf("%d blocks: read by offset %v, want %v", blocks, differs, byOffset)
		}
	}
}

// withoutIndexCRC returns the one-stream file without the CRC-32 of its
// index, under a footer whose backward size counts the index without it:
// the four bytes where that CRC-32 is read are then the footer's first.
func withoutIndexCRC(file []byte) []byte {
	backward := binary.LittleEndian.Uint32(file[len(file)-8:])
	out := bytes.Clone(file[:len(file)-16])

	var size [4]byte

	binary.LittleEndian.PutUint32(size[:], backward-1)

	footer := append(size[:], file[len(file)-4:len(file)-2]...)
	out = append(out, refCRC32(footer)...)
	out = append(out, footer...)

	return append(out, "YZ"...)
}

// withIndex returns the one-stream file with its index replaced by the
// fields given, from the indicator to the last record: padded, under its
// own CRC-32, before a footer that states its size.
func withIndex(file, fields []byte) []byte {
	backward := int(binary.LittleEndian.Uint32(file[len(file)-8:]))
	out := bytes.Clone(file[:len(file)-12-(backward+1)*4])

	index := refPad(bytes.Clone(fields))
	index = append(index, refCRC32(index)...)
	out = append(out, index...)

	var size [4]byte

	binary.LittleEndian.PutUint32(size[:], uint32(len(index)/4-1))

	footer := append(size[:], file[len(file)-4:len(file)-2]...)
	out = append(out, refCRC32(footer)...)
	out = append(out, footer...)

	return append(out, "YZ"...)
}

// TestContractIndexFieldsInTheFewestBytes: what the reference refuses,
// both readers refuse, as ErrCorrupt: a field of the index written in more
// bytes than its value needs, in an index whose CRC-32 holds and whose
// size the footer states. The record count, an unpadded size, an
// uncompressed size, and those of an empty block, whose uncompressed size
// is zero in either form: the value is the block's each time, and only its
// form is refused.
func TestContractIndexFieldsInTheFewestBytes(t *testing.T) {
	t.Parallel()

	// A block of five bytes, and an empty one: the end marker alone.
	blocks := []refBlock{rawBlock([]byte("xz!\n\n")), {lzma2: []byte{0x00}}}
	file := refStream(refOptions{check: flagCRC32, dictCode: 0}, blocks)

	// Each block is its twelve-byte header, its chunks and its four-byte
	// check.
	unpadded := func(b refBlock) uint64 { return uint64(12 + len(b.lzma2) + 4) }

	// long is v in one byte more than it needs.
	long := func(v uint64) []byte {
		b := refVLI(v)
		b[len(b)-1] |= 0x80

		return append(b, 0x00)
	}

	fields := func(form [5]func(uint64) []byte) []byte {
		values := [5]uint64{2, unpadded(blocks[0]), 5, unpadded(blocks[1]), 0}
		out := []byte{0x00}

		for i, v := range values {
			out = append(out, form[i](v)...)
		}

		return out
	}

	short := [5]func(uint64) []byte{refVLI, refVLI, refVLI, refVLI, refVLI}

	if !bytes.Equal(withIndex(file, fields(short)), file) {
		t.Fatal("the index rebuilt in the fewest bytes is not the reference's")
	}

	for i, name := range []string{
		"the record count",
		"an unpadded size",
		"an uncompressed size",
		"the unpadded size of an empty block",
		"the uncompressed size of an empty block",
	} {
		form := short
		form[i] = long

		f := withIndex(file, fields(form))
		if _, err := refParse(f); !errors.Is(err, errRefCorrupt) {
			t.Fatalf("%s in one byte more: the reference: %v, want corrupt", name, err)
		}

		sequential, parallel := both(f)
		for reader, got := range map[string]verdict{"sequential": sequential, "parallel": parallel} {
			if !errors.Is(got.err, xz.ErrCorrupt) {
				t.Errorf("%s in one byte more, %s: %d bytes, %v, want ErrCorrupt", name, reader, len(got.data), got.err)
			}
		}
	}
}

// lyingIndex returns file with one record of its one-stream index altered
// by delta on the first byte of the field (0 the unpadded size, 1 the
// uncompressed size) and the index CRC-32 recomputed, so only the records
// themselves disagree with the blocks. The footer's CRC covers the
// backward size and the flags, not the index, and stands.
func lyingIndex(file []byte, record, field, delta int) []byte {
	out := bytes.Clone(file)
	backward := int(binary.LittleEndian.Uint32(out[len(out)-8:]))
	start := len(out) - 12 - (backward+1)*4
	index := out[start : len(out)-12]

	p := &refParser{data: index, pos: 1}

	if _, err := p.vli(); err != nil {
		panic(err)
	}

	for i := 0; i <= record; i++ {
		for f := range 2 {
			at := p.pos

			if _, err := p.vli(); err != nil {
				panic(err)
			}

			if i == record && f == field {
				low := int(index[at]&0x7f) + delta
				if low < 0 || low > 0x7f {
					panic("the delta leaves the field's first byte")
				}

				index[at] = index[at]&0x80 | byte(low)
			}
		}
	}

	binary.LittleEndian.PutUint32(index[len(index)-4:], crc32.ChecksumIEEE(index[:len(index)-4]))

	return out
}

// failing serves n bytes of a file, then fails with err.
type failing struct {
	file []byte
	n    int
	err  error
	// once: asked again after it has said err, it says the file has ended.
	once bool
}

func (f *failing) Read(p []byte) (int, error) {
	if f.n == 0 {
		err := f.err
		if f.once {
			f.err = io.EOF
		}

		return 0, err
	}

	k := copy(p[:min(len(p), f.n)], f.file)
	f.file, f.n = f.file[k:], f.n-k

	return k, nil
}

// TestContractSourceErrors: an error of the source "is returned as it is"
// and matches no sentinel, one that wraps io.EOF or io.ErrUnexpectedEOF
// like any other: "The input's end is io.EOF itself, never an error
// wrapping it, and inside a stream it is io.ErrUnexpectedEOF.".
func TestContractSourceErrors(t *testing.T) {
	t.Parallel()

	data := cData(5000)
	file := refStream(refOptions{check: flagCRC64, dictCode: 20}, refBlocks(t, data, 1000))
	errSource := errors.New("source failed")
	wrappedEnd := fmt.Errorf("gone: %w", io.EOF)
	wrappedCut := fmt.Errorf("gone: %w", io.ErrUnexpectedEOF)

	for name, tc := range map[string]struct {
		cause, want error
		asItIs      bool
	}{
		"an error":                     {errSource, errSource, true},
		"a wrapped error":              {fmt.Errorf("read: %w", errSource), errSource, true},
		"io.EOF":                       {io.EOF, io.ErrUnexpectedEOF, false},
		"wrapping io.EOF":              {wrappedEnd, wrappedEnd, true},
		"wrapping io.ErrUnexpectedEOF": {wrappedCut, wrappedCut, true},
	} {
		r, err := xz.NewReader(&failing{file: file, n: len(file) / 2, err: tc.cause})
		if err != nil {
			t.Fatalf("%s: opening: %v", name, err)
		}

		_, err = io.ReadAll(r)
		if !errors.Is(err, tc.want) || (tc.asItIs && !errors.Is(err, tc.cause)) {
			t.Errorf("%s: %v, want %v", name, err, tc.want)
		}

		for _, sentinel := range []error{xz.ErrCorrupt, xz.ErrUnsupported, xz.ErrClosed} {
			if errors.Is(err, sentinel) {
				t.Errorf("%s: %v matches %v", name, err, sentinel)
			}
		}
	}
}

// TestContractSourceErrorsMatchingASentinel: an error of the source "is
// returned as it is" when it matches one of the package's own sentinels
// too, as the error of an xz.Reader this file is read through does: the
// reader returns that error, the source's, and ends, in a reader of every
// stream, of one, and with workers.
func TestContractSourceErrorsMatchingASentinel(t *testing.T) {
	t.Parallel()

	data := cData(5000)
	file := refStream(refOptions{check: flagCRC64, dictCode: 20}, refBlocks(t, data, 1000))

	done := make(chan struct{})

	go func() {
		defer close(done)

		for _, sentinel := range []error{xz.ErrCorrupt, xz.ErrUnsupported, xz.ErrClosed} {
			cause := fmt.Errorf("the file this one is read from: %w", sentinel)

			for name, opts := range map[string][]xz.Option{
				"every stream": nil,
				"one stream":   {xz.WithSingleStream()},
				"workers":      {xz.WithWorkers(4)},
			} {
				r, err := xz.NewReader(&failing{file: file, n: len(file) / 2, err: cause}, opts...)
				if err != nil {
					t.Errorf("%v, %s: opening: %v", sentinel, name, err)

					continue
				}

				_, err = io.ReadAll(r)
				//nolint:errorlint // the same error, untouched
				if err != cause {
					t.Errorf("%v, %s: %v, want the source's error as it is", sentinel, name, err)
				}

				_ = r.Close()
			}
		}
	}()

	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("a reader is still reading")
	}
}

// unreadable is a file with one byte it cannot serve: a read that reaches
// it, in order or by offset, stops short there with err, and the bytes
// after it are there for a read by offset. At len(file) that byte is the
// file's end, where the file then says err and not io.EOF.
type unreadable struct {
	file []byte
	at   int64
	err  error
	// early: a read that ends on the last byte before that one is told err
	// along with its bytes, as io.Reader allows.
	early bool
	// once: asked again after it has said err, the file says it has ended.
	once bool

	pos int64
	// ReadAt is called from every worker.
	told atomic.Bool
}

func (u *unreadable) ReadAt(p []byte, off int64) (int, error) {
	stop := int64(len(u.file))
	if off <= u.at {
		stop = u.at
	}

	n := 0
	if off < stop {
		n = copy(p, u.file[off:stop])
	}

	switch {
	case n == len(p) && (!u.early || off+int64(n) != u.at):
		return n, nil
	case stop != u.at, u.told.Swap(true) && u.once:
		return n, io.EOF
	default:
		return n, u.err
	}
}

func (u *unreadable) Read(p []byte) (int, error) {
	n, err := u.ReadAt(p, u.pos)
	u.pos += int64(n)

	return n, err
}

func (u *unreadable) Seek(offset int64, whence int) (int64, error) {
	switch whence {
	case io.SeekCurrent:
		offset += u.pos
	case io.SeekEnd:
		offset += int64(len(u.file))
	}

	u.pos = offset

	return offset, nil
}

// TestContractSourceErrorsWrappingTheEnd: an error of the source "is
// returned as it is. The input's end is io.EOF itself, never an error
// wrapping it": a source that fails with an error wrapping io.EOF, or one
// wrapping io.ErrUnexpectedEOF, has failed, wherever it does: in a stream
// header, a block, an index, a footer, the padding between two streams, or
// where the file ends. Each file is read with every byte of it in turn the
// one its source cannot serve, in order, as one stream, in order with
// workers and by offset with workers, with Read and with WriteTo, and the
// reading ends with the source's error, the same one, which the reader
// keeps; so it does when the source says its error along with the bytes
// before, and when it says io.EOF once it has said its error. Only a
// reading by offset of a file that is all there ends whole: it knows the
// size and asks for nothing past it. A file of one block is read in order,
// whatever its source.
func TestContractSourceErrorsWrappingTheEnd(t *testing.T) {
	t.Parallel()

	data := cData(1200)
	o := refOptions{check: flagCRC64, dictCode: 20}
	first := refStream(o, refBlocks(t, data[:200], 0))
	second := refStream(o, refBlocks(t, data[200:], 300))

	files := []struct {
		name            string
		file            []byte
		streams, blocks int
	}{
		{"one block", first, 1, 1},
		{"several blocks", second, 1, 4},
		{"two streams and the padding between", slices.Concat(first, make([]byte, 4), second), 2, 5},
	}

	inOrder := func(u *unreadable) io.Reader { return struct{ io.Reader }{u} }

	modes := []struct {
		name      string
		oneStream bool
		byOffset  bool
		open      func(u *unreadable) (*xz.Reader, error)
	}{
		{"in order", false, false, func(u *unreadable) (*xz.Reader, error) {
			return xz.NewReader(inOrder(u))
		}},
		{"one stream", true, false, func(u *unreadable) (*xz.Reader, error) {
			return xz.NewReader(inOrder(u), xz.WithSingleStream())
		}},
		{"workers on a stream", false, false, func(u *unreadable) (*xz.Reader, error) {
			return xz.NewReader(inOrder(u), xz.WithWorkers(4))
		}},
		{"workers", false, true, func(u *unreadable) (*xz.Reader, error) {
			return xz.NewReader(u, xz.WithWorkers(4))
		}},
	}

	// A source that says io.EOF after its error is not read by offset: what
	// reading the indexes met is not kept, and the file is then read in
	// order from a source that has said its error already.
	sources := []struct {
		name        string
		early, once bool
		byOffset    bool
	}{
		{"its error for good", false, false, true},
		{"its error along with the bytes before", true, false, true},
		{"its error once", false, true, false},
	}

	// read is how reading u ends, with Read or with WriteTo, and what the
	// reader says when asked again, either way.
	read := func(open func(u *unreadable) (*xz.Reader, error), u *unreadable, writeTo bool) (end, read, written error) {
		r, err := open(u)
		if err != nil {
			return err, err, err
		}

		defer func() { _ = r.Close() }()

		if writeTo {
			_, end = r.WriteTo(io.Discard)
		} else {
			_, end = io.ReadAll(r)
		}

		_, read = r.Read(make([]byte, 16))
		_, written = r.WriteTo(io.Discard)

		return end, read, written
	}

	for _, cause := range []error{
		fmt.Errorf("gone: %w", io.EOF),
		fmt.Errorf("gone: %w", io.ErrUnexpectedEOF),
	} {
		for _, m := range modes {
			for _, f := range files {
				if m.oneStream && f.streams > 1 {
					continue
				}

				for _, s := range sources {
					if m.byOffset && !s.byOffset {
						continue
					}

					for at := range len(f.file) + 1 {
						for _, writeTo := range []bool{false, true} {
							// What the reading ends with, and a later Read.
							want, again := cause, cause
							if m.byOffset && f.blocks > 1 && at == len(f.file) {
								want, again = nil, io.EOF
							}

							u := &unreadable{file: f.file, at: int64(at), err: cause, early: s.early, once: s.once}

							end, read, written := read(m.open, u, writeTo)
							//nolint:errorlint // the same error, untouched
							if end != want || read != again || written != want {
								t.Errorf(
									"%s, %s, byte %d of %d says %q, %s, WriteTo %t: %v, then Read %v and WriteTo %v; want %v, %v, %v",
									m.name,
									f.name,
									at,
									len(f.file),
									cause,
									s.name,
									writeTo,
									end,
									read,
									written,
									want,
									again,
									want,
								)
							}
						}
					}
				}
			}
		}
	}
}

// TestContractSourceErrorWhereARecordEndsABlock: with workers, a block
// that goes on past where its index record ends it is ErrCorrupt in a file
// that is all there. A source that says an error along with the last bytes
// the record gives the block has failed, and its error "is returned as it
// is", one that wraps io.EOF or io.ErrUnexpectedEOF like any other.
func TestContractSourceErrorWhereARecordEndsABlock(t *testing.T) {
	t.Parallel()

	o := refOptions{check: flagCRC64, dictCode: 20}
	blocks := refBlocks(t, cData(1200), 300)

	// Four bytes taken from the first block's record and given to the
	// second's: the indexes read, and the first block is cut in its check.
	file := lyingIndex(lyingIndex(refStream(o, blocks), 0, 0, -4), 1, 0, 4)
	end := int64(12 + len(refBlockHeader(o, blocks[0])) + len(refPad(bytes.Clone(blocks[0].lzma2))) + 8 - 4)

	r, err := xz.NewReader(bytes.NewReader(file), xz.WithWorkers(4))
	if err != nil {
		t.Fatal(err)
	}

	if _, err = io.ReadAll(r); !errors.Is(err, xz.ErrCorrupt) {
		t.Errorf("a file that is all there: %v, want ErrCorrupt", err)
	}

	_ = r.Close()

	for _, cause := range []error{
		errors.New("source failed"),
		fmt.Errorf("gone: %w", io.EOF),
		fmt.Errorf("gone: %w", io.ErrUnexpectedEOF),
	} {
		r, err = xz.NewReader(&unreadable{file: file, at: end, err: cause, early: true}, xz.WithWorkers(4))
		if err != nil {
			t.Fatalf("%q: opening: %v", cause, err)
		}

		_, err = io.ReadAll(r)
		//nolint:errorlint // the same error, untouched
		if err != cause {
			t.Errorf("a source that says %q there: %v, want its error as it is", cause, err)
		}

		_ = r.Close()
	}
}

// TestContractDictSizeStated: "every block header states the size, rounded
// up to the next one the format has a code for: a power of two, or one and
// a half times one". The code is the fifth byte of a block header whose
// chain is LZMA2 alone, after the twelve of the stream header.
func TestContractDictSizeStated(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name string
		size int
		code byte
	}{
		{"4 MiB is a power of two", 4 << 20, 20},
		{"a byte above 4 MiB is 6 MiB", 4<<20 + 1, 21},
		{"5 MiB is 6 MiB", 5 << 20, 21},
		{"6 MiB is one and a half times 4 MiB", 6 << 20, 21},
		{"a byte above 6 MiB is 8 MiB", 6<<20 + 1, 22},
	} {
		var out bytes.Buffer

		w, err := xz.NewWriter(&out, xz.WithDictSize(tc.size))
		if err != nil {
			t.Fatalf("%s: %v", tc.name, err)
		}

		if _, err = w.Write([]byte("x")); err != nil {
			t.Fatalf("%s: %v", tc.name, err)
		}

		if err = w.Close(); err != nil {
			t.Fatalf("%s: %v", tc.name, err)
		}

		if got := out.Bytes()[12+4]; got != tc.code {
			t.Errorf("%s: the block header states code %d, want %d", tc.name, got, tc.code)
		}
	}
}

// miscounting takes everything it is given and reports a count of its own
// for its first Write of anything: len(p)+delta.
type miscounting struct {
	delta int
	lied  bool
}

func (w *miscounting) Write(p []byte) (int, error) {
	if !w.lied && len(p) > 0 {
		w.lied = true

		return len(p) + w.delta, nil
	}

	return len(p), nil
}

// TestContractWriteToHoldsItsWriterToItsCount: under WriteTo, and so under
// io.Copy, w "is held to its count": a writer that reports more than it
// was given, less than it was given, or less than nothing, with no error,
// ends the copy with an error and a count that is not negative, and is no
// panic. A count 5001 under is less than nothing for every reader, the
// in-order ones included, which hand the writer all 5000 bytes at once.
func TestContractWriteToHoldsItsWriterToItsCount(t *testing.T) {
	t.Parallel()

	data := cData(5000)
	file := refStream(refOptions{check: flagCRC32, dictCode: 20}, refBlocks(t, data, 1000))

	for name, open := range readers() {
		for _, delta := range []int{1, -1, -1001, -len(data) - 1} {
			r, err := open(file)
			if err != nil {
				t.Fatal(err)
			}

			n, err := io.Copy(&miscounting{delta: delta}, r)
			if err == nil || n < 0 {
				t.Errorf("%s, a count off by %d: %d bytes copied of %d, %v", name, delta, n, len(data), err)
			}

			if delta == -1 && !errors.Is(err, io.ErrShortWrite) {
				t.Errorf("%s, a count one short: %v, want io.ErrShortWrite", name, err)
			}

			if cerr := r.Close(); cerr != nil {
				t.Errorf("%s: Close: %v", name, cerr)
			}
		}
	}
}

// holed is a file that is whole until armed, and then serves nothing of
// thirty bytes of itself: a read that reaches them stops short there.
type holed struct {
	*bytes.Reader

	hole  int64
	armed bool
}

func (h *holed) ReadAt(p []byte, off int64) (int, error) {
	if !h.armed || off+int64(len(p)) <= h.hole || off >= h.hole+30 {
		return h.Reader.ReadAt(p, off)
	}

	n, _ := h.Reader.ReadAt(p[:max(0, h.hole-off)], off)

	return n, io.EOF
}

// TestContractSourceServesLess: with workers, a source that stops serving
// part of a block after the file was opened whole is io.ErrUnexpectedEOF,
// "a stream cut short": the index is right and the bytes are not there,
// which is the transport's doing and not the file's.
func TestContractSourceServesLess(t *testing.T) {
	t.Parallel()

	data := cData(5000)
	file := refStream(refOptions{check: flagCRC64, dictCode: 20}, refBlocks(t, data, 1000))

	// Past the stream header and the first block's header, inside its data.
	in := &holed{Reader: bytes.NewReader(file), hole: 40}

	r, err := xz.NewReader(in, xz.WithWorkers(2))
	if err != nil {
		t.Fatal(err)
	}

	in.armed = true

	_, err = io.ReadAll(r)
	if !errors.Is(err, io.ErrUnexpectedEOF) || errors.Is(err, xz.ErrCorrupt) {
		t.Errorf("%v, want io.ErrUnexpectedEOF and no match of ErrCorrupt", err)
	}
}

// TestContractLyingIndex: an index whose record disagrees with the block it
// describes, under a valid index CRC, is the file a hostile writer makes;
// the reference refuses it and so do both readers, whether the lie is the
// unpadded size, by which the parallel reader locates the blocks, or the
// uncompressed size, in the first record or the last, and whether it says
// more than the block holds or less. "Sizes that disagree" are ErrCorrupt:
// the file is all there, so neither reader may call it cut short.
func TestContractLyingIndex(t *testing.T) {
	t.Parallel()

	data := cData(600)

	for cname, check := range checks() {
		for _, sizes := range []bool{false, true} {
			file := refStream(refOptions{check: check.flags, sizes: sizes, dictCode: 20}, refBlocks(t, data, 250))

			if _, err := refParse(file); err != nil {
				t.Fatal(err)
			}

			for record := range 3 {
				for _, lie := range []struct {
					name         string
					field, delta int
				}{
					{"unpadded +1", 0, 1},
					{"unpadded -4", 0, -4},
					{"unpadded +4", 0, 4},
					{"uncompressed +1", 1, 1},
					{"uncompressed -1", 1, -1},
				} {
					bad := lyingIndex(file, record, lie.field, lie.delta)
					what := cname + ", sizes " + strconv.FormatBool(sizes) +
						": record " + strconv.Itoa(record) + " " + lie.name

					if _, err := refParse(bad); err == nil {
						t.Fatalf("%s: the reference accepts the lie", what)
					}

					sequential, parallel := both(bad)

					if !errors.Is(sequential.err, xz.ErrCorrupt) {
						t.Errorf("%s, sequential: %v, want an error matching ErrCorrupt", what, sequential.err)
					}

					if !errors.Is(parallel.err, xz.ErrCorrupt) {
						t.Errorf("%s, parallel: %v, want an error matching ErrCorrupt", what, parallel.err)
					}
				}
			}

			// Four bytes taken from one block and given to another: the
			// sum the parallel reader holds the stream to stands, and only
			// the blocks tell, the first by running out of its section.
			for _, move := range [][2]int{{0, 1}, {1, 2}, {2, 0}} {
				bad := lyingIndex(lyingIndex(file, move[0], 0, -4), move[1], 0, 4)
				what := cname + ", sizes " + strconv.FormatBool(sizes) + ": four bytes moved from record " +
					strconv.Itoa(move[0]) + " to " + strconv.Itoa(move[1])

				if _, err := refParse(bad); err == nil {
					t.Fatalf("%s: the reference accepts the lie", what)
				}

				sequential, parallel := both(bad)

				if !errors.Is(sequential.err, xz.ErrCorrupt) {
					t.Errorf("%s, sequential: %v, want an error matching ErrCorrupt", what, sequential.err)
				}

				if !errors.Is(parallel.err, xz.ErrCorrupt) {
					t.Errorf("%s, parallel: %v, want an error matching ErrCorrupt", what, parallel.err)
				}
			}
		}
	}
}

// readers are the three ways a file is read: in order, with workers on an
// input that cannot be read by offset (so in order again), and with workers
// through the indexes.
func readers() map[string]func(file []byte) (*xz.Reader, error) {
	return map[string]func(file []byte) (*xz.Reader, error){
		"in order": func(file []byte) (*xz.Reader, error) {
			return xz.NewReader(bytes.NewReader(file))
		},
		"workers on a stream": func(file []byte) (*xz.Reader, error) {
			return xz.NewReader(bytes.NewBuffer(file), xz.WithWorkers(4))
		},
		"workers": func(file []byte) (*xz.Reader, error) {
			return xz.NewReader(bytes.NewReader(file), xz.WithWorkers(4))
		},
	}
}

// TestContractReaderKeepsItsFirstError: "its first error is the one every
// later call returns". After a Read has failed, the next ones return that
// error and no byte, and so does WriteTo, where the bytes after the fault
// are a whole valid file: a block header with a wrong CRC before a valid
// block, a wrong check before the right one, a byte after the stream of a
// single-stream reader, an index with a wrong CRC.
func TestContractReaderKeepsItsFirstError(t *testing.T) {
	t.Parallel()

	data := cData(1 << 10)
	o := refOptions{check: flagCRC32, dictCode: 20}
	block := refBlocks(t, data, 0)
	good := refStream(o, block)

	header := refBlockHeader(o, block[0])
	header[len(header)-1] ^= 0xff

	// The index is the last thing before the 12 bytes of the footer, its
	// CRC-32 the last four of it; the block's check, four bytes, ends where
	// the index starts.
	indexSize := (int(binary.LittleEndian.Uint32(good[len(good)-8:])) + 1) * 4
	checkEnd := len(good) - 12 - indexSize

	wrongCheck := slices.Clone(good[:checkEnd])
	wrongCheck[checkEnd-1] ^= 0xff
	wrongCheck = append(append(wrongCheck, good[checkEnd-4:checkEnd]...), good[checkEnd:]...)

	wrongIndex := slices.Clone(good)
	wrongIndex[len(good)-13] ^= 0xff

	for _, tc := range []struct {
		name string
		file []byte
		opts []xz.Option
	}{
		{"a block header with a wrong CRC, then the valid file", slices.Concat(good[:12], header, good[12:]), nil},
		{"a wrong check, then the right one", wrongCheck, nil},
		{"a byte after the stream", append(slices.Clone(good), 1), []xz.Option{xz.WithSingleStream()}},
		{"an index with a wrong CRC", wrongIndex, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			if _, err := refParse(tc.file); err == nil && len(tc.opts) == 0 {
				t.Fatal("the reference accepts the file")
			}

			r, err := xz.NewReader(bytes.NewReader(tc.file), tc.opts...)
			if err != nil {
				t.Fatal(err)
			}

			var first error

			buf := make([]byte, 4<<10)
			for first == nil {
				_, first = r.Read(buf)
			}

			if !errors.Is(first, xz.ErrCorrupt) {
				t.Fatalf("the first error is %v, want one matching ErrCorrupt", first)
			}

			for range 3 {
				//nolint:errorlint // the same error, not one like it
				if n, rerr := r.Read(buf); n != 0 || rerr != first {
					t.Fatalf("Read after %q: %d bytes, %v", first, n, rerr)
				}
			}

			//nolint:errorlint // the same error, not one like it
			if n, werr := r.WriteTo(io.Discard); n != 0 || werr != first {
				t.Errorf("WriteTo after %q: %d bytes, %v", first, n, werr)
			}
		})
	}
}

// TestContractReaderEndIsFinal: after io.EOF every Read returns io.EOF and
// no byte, an empty one included, however the file is read.
func TestContractReaderEndIsFinal(t *testing.T) {
	t.Parallel()

	data := cData(5000)
	file := refStream(refOptions{check: flagCRC64, dictCode: 20}, refBlocks(t, data, 1000))

	for name, open := range readers() {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			r, err := open(file)
			if err != nil {
				t.Fatal(err)
			}

			if got, rerr := io.ReadAll(r); rerr != nil || !bytes.Equal(got, data) {
				t.Fatalf("%d bytes, %v", len(got), rerr)
			}

			for _, p := range [][]byte{nil, {}, make([]byte, 1), make([]byte, 100)} {
				//nolint:errorlint // io.EOF itself: callers compare it with ==
				if n, rerr := r.Read(p); n != 0 || rerr != io.EOF {
					t.Errorf("Read of %d bytes after the end: %d, %v", len(p), n, rerr)
				}
			}
		})
	}
}

// TestContractReaderClose: "Close closes the reader: Read and WriteTo then
// return an error matching ErrClosed, unless the reader had already ended
// or failed, which it keeps reporting", whatever the input and the workers;
// and Close returns nil, a second time too.
func TestContractReaderClose(t *testing.T) {
	t.Parallel()

	data := cData(5000)
	file := refStream(refOptions{check: flagCRC64, dictCode: 20}, refBlocks(t, data, 1000))
	cut := file[:len(file)-20]

	for name, open := range readers() {
		t.Run(name+", closed before the end", func(t *testing.T) {
			t.Parallel()

			r, err := open(file)
			if err != nil {
				t.Fatal(err)
			}

			if _, err = io.ReadFull(r, make([]byte, 1500)); err != nil {
				t.Fatal(err)
			}

			for range 2 {
				if cerr := r.Close(); cerr != nil {
					t.Fatalf("Close: %v", cerr)
				}
			}

			if n, rerr := r.Read(make([]byte, 100)); n != 0 || !errors.Is(rerr, xz.ErrClosed) {
				t.Errorf("Read after Close: %d bytes, %v", n, rerr)
			}

			if n, werr := r.WriteTo(io.Discard); n != 0 || !errors.Is(werr, xz.ErrClosed) {
				t.Errorf("WriteTo after Close: %d bytes, %v", n, werr)
			}
		})

		t.Run(name+", closed at the end", func(t *testing.T) {
			t.Parallel()

			r, err := open(file)
			if err != nil {
				t.Fatal(err)
			}

			if _, err = io.ReadAll(r); err != nil {
				t.Fatal(err)
			}

			if cerr := r.Close(); cerr != nil {
				t.Fatalf("Close: %v", cerr)
			}

			//nolint:errorlint // io.EOF itself: callers compare it with ==
			if n, rerr := r.Read(make([]byte, 100)); n != 0 || rerr != io.EOF {
				t.Errorf("Read after the end and Close: %d bytes, %v", n, rerr)
			}
		})

		t.Run(name+", closed after a failure", func(t *testing.T) {
			t.Parallel()

			r, err := open(cut)
			if err != nil {
				// The file is refused when it is opened: no reader to close.
				return
			}

			_, first := io.ReadAll(r)
			if first == nil {
				t.Fatal("a file cut short was read to its end")
			}

			if cerr := r.Close(); cerr != nil {
				t.Fatalf("Close: %v", cerr)
			}

			//nolint:errorlint // the same error, not one like it
			if n, rerr := r.Read(make([]byte, 100)); n != 0 || rerr != first {
				t.Errorf("Read after %q and Close: %d bytes, %v", first, n, rerr)
			}
		})
	}
}

// closingInput serves the first half of a file, then closes the reader that
// reads it, from inside its own Read, and fails.
type closingInput struct {
	file []byte
	pos  int
	r    *xz.Reader
}

var errInputGone = errors.New("the input is gone")

func (in *closingInput) Read(p []byte) (int, error) {
	if in.pos >= len(in.file)/2 {
		_ = in.r.Close()

		return 0, errInputGone
	}

	n := copy(p, in.file[in.pos:len(in.file)/2])
	in.pos += n

	return n, nil
}

// TestContractReaderCloseDuringRead: a Close that comes while a Read is at
// work is the reader's first error, whatever that Read then meets: the Read
// returns what it met, the input's own error, and every later one matches
// ErrClosed.
func TestContractReaderCloseDuringRead(t *testing.T) {
	t.Parallel()

	file := refStream(refOptions{check: flagCRC64, dictCode: 20}, refBlocks(t, cData(5000), 1000))
	in := &closingInput{file: file}

	r, err := xz.NewReader(in)
	if err != nil {
		t.Fatal(err)
	}

	in.r = r

	//nolint:errorlint // the input's error, untouched
	if _, rerr := io.ReadAll(r); rerr != errInputGone {
		t.Fatalf("the Read the input failed under: %v, want the input's error", rerr)
	}

	if n, rerr := r.Read(make([]byte, 100)); n != 0 || !errors.Is(rerr, xz.ErrClosed) {
		t.Errorf("the next Read: %d bytes, %v, want an error matching ErrClosed", n, rerr)
	}
}

// closingWriter closes the reader from another goroutine during its first
// Write, waits for that Close to return, and goes on accepting.
type closingWriter struct {
	r      *xz.Reader
	closed bool
}

func (w *closingWriter) Write(p []byte) (int, error) {
	if !w.closed {
		w.closed = true

		done := make(chan struct{})

		go func() {
			_ = w.r.Close()

			close(done)
		}()

		<-done
	}

	return len(p), nil
}

// TestContractCloseDuringWriteTo: a copy cut by a Close from another
// goroutine is never reported as a whole one. With 300 blocks and four
// workers the Close lands long before the end, so WriteTo and io.Copy
// return an error matching ErrClosed, every time.
func TestContractCloseDuringWriteTo(t *testing.T) {
	t.Parallel()

	data := cData(300 * 2000)
	file := refStream(refOptions{check: flagCRC32, dictCode: 20}, refBlocks(t, data, 2000))

	for name, cp := range map[string]func(w io.Writer, r *xz.Reader) (int64, error){
		"WriteTo": func(w io.Writer, r *xz.Reader) (int64, error) { return r.WriteTo(w) },
		"io.Copy": func(w io.Writer, r *xz.Reader) (int64, error) { return io.Copy(w, r) },
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			for trial := range 100 {
				r, err := xz.NewReader(bytes.NewReader(file), xz.WithWorkers(4))
				if err != nil {
					t.Fatal(err)
				}

				n, err := cp(&closingWriter{r: r}, r)
				if !errors.Is(err, xz.ErrClosed) {
					t.Fatalf("trial %d: %d of %d bytes copied, %v", trial, n, len(data), err)
				}
			}
		})
	}
}

// hesitant serves a file and answers once with no byte and no error before
// the byte at pause, which io.Reader allows and asks callers to take as
// nothing having happened.
type hesitant struct {
	data   []byte
	pause  int
	pos    int
	paused bool
}

func (h *hesitant) Read(p []byte) (int, error) {
	if h.pos == h.pause && !h.paused {
		h.paused = true

		return 0, nil
	}

	if h.pos == len(h.data) {
		return 0, io.EOF
	}

	end := len(h.data)
	if h.pos < h.pause {
		end = h.pause
	}

	n := copy(p, h.data[h.pos:end])
	h.pos += n

	return n, nil
}

// readWithin reads r to its first error in at most calls Reads, and says
// whether it got there: a reader that goes on answering with nothing is
// stopped, not waited for.
func readWithin(r io.Reader, calls int) (out []byte, ended bool, err error) {
	buf := make([]byte, 512)

	for range calls {
		n, rerr := r.Read(buf)
		out = append(out, buf[:n]...)

		if rerr != nil {
			return out, true, rerr
		}
	}

	return out, false, nil
}

// TestContractSingleStream: "WithSingleStream makes the reader stop after
// the first xz stream instead of continuing through stream padding into
// further concatenated streams. Any byte after the stream, padding
// included, is then reported as corruption". A stream with nothing after it
// is read to io.EOF; with a byte, padding or a second stream after it, its
// data come with an error matching ErrCorrupt and nothing of what follows,
// also when the input first answers with no byte and no error, which says
// nothing either way; and an input that fails where the stream ends is its
// own error, "returned as it is". With workers too: a reader of one stream
// reads in order.
func TestContractSingleStream(t *testing.T) {
	t.Parallel()

	data := cData(3000)
	o := refOptions{check: flagCRC32, dictCode: 20}
	stream := refStream(o, refBlocks(t, data[:2000], 1000))
	second := refStream(o, refBlocks(t, data[2000:], 0))
	two := append(bytes.Clone(stream), second...)
	errSource := errors.New("source failed")

	for name, tc := range map[string]struct {
		in   func() io.Reader
		want error
	}{
		"the stream alone": {
			func() io.Reader { return bytes.NewReader(stream) }, io.EOF,
		},
		"the stream, an empty answer, the end": {
			func() io.Reader { return &hesitant{data: stream, pause: len(stream)} }, io.EOF,
		},
		"a byte after": {
			func() io.Reader { return bytes.NewReader(append(bytes.Clone(stream), 1)) }, xz.ErrCorrupt,
		},
		"padding after": {
			func() io.Reader { return bytes.NewReader(append(bytes.Clone(stream), 0, 0, 0, 0)) }, xz.ErrCorrupt,
		},
		"a second stream after": {
			func() io.Reader { return bytes.NewReader(two) }, xz.ErrCorrupt,
		},
		"an empty answer, then a second stream": {
			func() io.Reader { return &hesitant{data: two, pause: len(stream)} }, xz.ErrCorrupt,
		},
		"an input that fails after the stream": {
			func() io.Reader { return &failing{file: stream, n: len(stream), err: errSource} }, errSource,
		},
	} {
		for oname, opts := range map[string][]xz.Option{
			"no workers": {xz.WithSingleStream()},
			"workers":    {xz.WithSingleStream(), xz.WithWorkers(4)},
		} {
			r, err := xz.NewReader(tc.in(), opts...)
			if err != nil {
				t.Fatalf("%s, %s: NewReader: %v", name, oname, err)
			}

			got, ended, err := readWithin(r, 1000)
			if !ended {
				t.Errorf("%s, %s: no error after 1000 Reads and %d bytes", name, oname, len(got))

				continue
			}

			switch {
			//nolint:errorlint // io.EOF itself where the stream ends: callers compare it with ==
			case tc.want == io.EOF && err != io.EOF, !errors.Is(err, tc.want):
				t.Errorf("%s, %s: %v, want %v", name, oname, err, tc.want)
			case errors.Is(err, errSource) && (errors.Is(err, xz.ErrCorrupt) || errors.Is(err, io.ErrUnexpectedEOF)):
				t.Errorf("%s, %s: the input's error matches a sentinel: %v", name, oname, err)
			}

			if !bytes.Equal(got, data[:2000]) {
				t.Errorf("%s, %s: %d bytes, want the %d of the first stream", name, oname, len(got), 2000)
			}
		}
	}
}

// tally is a writer that keeps what it is given and counts the Writes of
// nothing.
type tally struct {
	buf   bytes.Buffer
	empty int
}

func (w *tally) Write(p []byte) (int, error) {
	if len(p) == 0 {
		w.empty++
	}

	return w.buf.Write(p)
}

// TestContractWriteToEveryByte: "WriteTo writes the whole remaining
// uncompressed data to w". However the file is read, and at sizes around
// the 32 KiB a reader in order copies by, the writer gets every byte and
// WriteTo counts them, a file of one byte and a file of none included;
// after a Read took the first byte, it is the rest; and the writer is given
// data, never a Write of nothing. io.Copy, which hands the copy to WriteTo,
// does the same.
func TestContractWriteToEveryByte(t *testing.T) {
	t.Parallel()

	const piece = 32 << 10

	all := cData(2*piece + 1)

	for _, size := range []int{0, 1, 2, piece - 1, piece, piece + 1, 2 * piece, 2*piece + 1} {
		data := all[:size]
		file := refStream(refOptions{check: flagCRC32, dictCode: 20}, refBlocks(t, data, 9000))

		for name, open := range readers() {
			for _, first := range []int{0, 1} {
				if first > size {
					continue
				}

				for cname, cp := range map[string]func(w io.Writer, r *xz.Reader) (int64, error){
					"WriteTo": func(w io.Writer, r *xz.Reader) (int64, error) { return r.WriteTo(w) },
					"io.Copy": func(w io.Writer, r *xz.Reader) (int64, error) { return io.Copy(w, r) },
				} {
					what := fmt.Sprintf("%d bytes, %s, %s after a Read of %d", size, name, cname, first)

					r, err := open(file)
					if err != nil {
						t.Fatalf("%s: %v", what, err)
					}

					if _, err = io.ReadFull(r, make([]byte, first)); err != nil {
						t.Fatalf("%s: the Read: %v", what, err)
					}

					var w tally

					n, err := cp(&w, r)
					if err != nil || n != int64(size-first) || !bytes.Equal(w.buf.Bytes(), data[first:]) {
						t.Errorf("%s: %d, %v; the writer got %d bytes, want the %d left",
							what, n, err, w.buf.Len(), size-first)
					}

					if w.empty != 0 {
						t.Errorf("%s: %d Writes of nothing", what, w.empty)
					}

					_ = r.Close()
				}
			}
		}
	}
}

// TestContractMaxDictSizeWhereItIsMet: "WithMaxDictSize bounds the dictionary a block
// header may ask for: a block asking for more is refused with
// ErrUnsupported", and the file is not corrupt for it. A block asking for
// the bound itself decodes. In order and with workers on blocks decoded at
// once, when every block asks for more and when only a later stream's do:
// the blocks before it are read, and the one asking for more is an error,
// never a block of no data.
func TestContractMaxDictSizeWhereItIsMet(t *testing.T) {
	t.Parallel()

	const (
		limit     = 1 << 20
		atLimit   = 16 // the dictionary size code of 1 MiB
		overLimit = 17 // of 1.5 MiB
	)

	data := cData(4000)
	within := refStream(refOptions{check: flagCRC32, dictCode: atLimit}, refBlocks(t, data[:2000], 500))
	over := refStream(refOptions{check: flagCRC32, dictCode: overLimit}, refBlocks(t, data[2000:], 500))

	for name, tc := range map[string]struct {
		file   []byte
		before []byte // what is read before the refusal
		whole  bool
	}{
		"every block at the bound":         {within, data[:2000], true},
		"every block over":                 {over, nil, false},
		"a later stream's blocks over":     {refFile(0, within, over), data[:2000], false},
		"over, then a stream at the bound": {refFile(0, over, within), nil, false},
	} {
		for oname, opts := range map[string][]xz.Option{
			"in order": {xz.WithMaxDictSize(limit)},
			"workers":  {xz.WithMaxDictSize(limit), xz.WithWorkers(4)},
		} {
			var got []byte

			r, err := xz.NewReader(bytes.NewReader(tc.file), opts...)
			if err == nil {
				got, err = io.ReadAll(r)
				_ = r.Close()
			}

			if tc.whole {
				if err != nil || !bytes.Equal(got, tc.before) {
					t.Errorf("%s, %s: %d bytes, %v", name, oname, len(got), err)
				}

				continue
			}

			if !errors.Is(err, xz.ErrUnsupported) || errors.Is(err, xz.ErrCorrupt) {
				t.Errorf("%s, %s: %v, want an error matching ErrUnsupported alone", name, oname, err)
			}

			if !bytes.Equal(got, tc.before) {
				t.Errorf("%s, %s: %d bytes before the refusal, want %d", name, oname, len(got), len(tc.before))
			}
		}
	}
}

// refIndex returns where the index of a one-stream file starts and the
// records it holds.
func refIndex(file []byte) (start int, records []refRecord) {
	backward := int(binary.LittleEndian.Uint32(file[len(file)-8:]))
	start = len(file) - 12 - (backward+1)*4
	p := &refParser{data: file, pos: start + 1}

	count, err := p.vli()
	if err != nil {
		panic(err)
	}

	for range count {
		unpadded, uerr := p.vli()
		if uerr != nil {
			panic(uerr)
		}

		uncompressed, uerr := p.vli()
		if uerr != nil {
			panic(uerr)
		}

		records = append(records, refRecord{unpadded, uncompressed})
	}

	return start, records
}

// refIndexed ends a stream: to body, a stream header and what stands for
// its blocks, it appends an index of the records given, under a valid
// CRC-32, and the footer that goes with that index, whatever the blocks
// are.
func refIndexed(body []byte, records []refRecord) []byte {
	index := []byte{0x00}
	index = append(index, refVLI(uint64(len(records)))...)

	for _, rec := range records {
		index = append(index, refVLI(rec.unpadded)...)
		index = append(index, refVLI(rec.uncompressed)...)
	}

	index = refPad(index)
	index = append(index, refCRC32(index)...)

	var backward [4]byte

	binary.LittleEndian.PutUint32(backward[:], uint32(len(index)/4-1))

	footer := append(backward[:], body[6:8]...)

	out := append(bytes.Clone(body), index...)
	out = append(out, refCRC32(footer)...)
	out = append(out, footer...)

	return append(out, "YZ"...)
}

// TestContractLyingIndexBeforeAnotherStream: an index whose records cannot
// be those of any blocks its stream holds, under a valid index CRC and in a
// stream with whole streams after it, is refused by the reference and, as
// ErrCorrupt, by both readers: an unpadded size of zero, one larger than
// the file, an uncompressed size no block of that size decodes to. The
// reader with workers finds the streams from the end of the file, and
// "workers change how fast a file is read and what it costs in memory, not
// the data, nor what a file is refused as": it does not read the file as
// the streams after the lie.
func TestContractLyingIndexBeforeAnotherStream(t *testing.T) {
	t.Parallel()

	data := cData(1200)
	o := refOptions{check: flagCRC32, dictCode: 20}
	first := refStream(o, refBlocks(t, data[:600], 250))
	later := refStream(o, refBlocks(t, data[600:], 250))

	start, records := refIndex(first)

	for record := range records {
		for name, lie := range map[string]func(r *refRecord){
			"an unpadded size of zero":              func(r *refRecord) { r.unpadded = 0 },
			"an unpadded size past the file":        func(r *refRecord) { r.unpadded = 1 << 40 },
			"an uncompressed size no block reaches": func(r *refRecord) { r.uncompressed = 1 << 50 },
		} {
			lying := slices.Clone(records)
			lie(&lying[record])

			bad := refIndexed(first[:start], lying)

			for fname, file := range map[string][]byte{
				"alone":            bad,
				"before a stream":  refFile(0, bad, later),
				"before padding":   refFile(8, bad, later),
				"before two":       refFile(0, bad, later, later),
				"between streams":  refFile(0, later, bad, later),
				"the last of two":  refFile(0, later, bad),
				"before an empty":  refFile(0, bad, refStream(o, nil)),
				"an empty between": refFile(0, bad, refStream(o, nil), later),
			} {
				what := "record " + strconv.Itoa(record) + ", " + name + ", " + fname

				if _, err := refParse(file); err == nil {
					t.Fatalf("%s: the reference accepts the lie", what)
				}

				sequential, parallel := both(file)

				if !errors.Is(sequential.err, xz.ErrCorrupt) {
					t.Errorf("%s, sequential: %d bytes, %v, want an error matching ErrCorrupt",
						what, len(sequential.data), sequential.err)
				}

				if !errors.Is(parallel.err, xz.ErrCorrupt) {
					t.Errorf("%s, parallel: %d bytes, %v, want an error matching ErrCorrupt",
						what, len(parallel.data), parallel.err)
				}
			}
		}
	}
}

// TestContractPaddingBeforeTheFirstStream: stream padding is between
// streams or after the last. A file that opens with it holds no stream
// where one must be: the reference refuses it and both readers do, as
// ErrCorrupt, whether the streams after the padding have one block or
// several to decode at once, and whatever follows them.
func TestContractPaddingBeforeTheFirstStream(t *testing.T) {
	t.Parallel()

	data := cData(1200)
	o := refOptions{check: flagCRC32, dictCode: 20}
	one := refStream(o, refBlocks(t, data[:600], 0))
	several := refStream(o, refBlocks(t, data[600:], 200))

	for _, padding := range []int{4, 8, 4096, 40 << 10} {
		for name, rest := range map[string][]byte{
			"a stream of one block":      one,
			"a stream of several blocks": several,
			"two streams":                refFile(0, several, several),
			"two streams and padding":    refFile(padding, several, one),
			"an empty stream":            refStream(o, nil),
		} {
			file := append(make([]byte, padding), rest...)
			what := strconv.Itoa(padding) + " bytes of padding, then " + name

			if _, err := refParse(file); err == nil {
				t.Fatalf("%s: the reference accepts it", what)
			}

			sequential, parallel := both(file)

			if !errors.Is(sequential.err, xz.ErrCorrupt) {
				t.Errorf("%s, sequential: %d bytes, %v, want an error matching ErrCorrupt",
					what, len(sequential.data), sequential.err)
			}

			if !errors.Is(parallel.err, xz.ErrCorrupt) {
				t.Errorf("%s, parallel: %d bytes, %v, want an error matching ErrCorrupt",
					what, len(parallel.data), parallel.err)
			}
		}
	}
}

// fetchFailing is a file whose nth fetch by offset fails, having read
// nothing; every other fetch, and reading it in order, serve the file.
type fetchFailing struct {
	*bytes.Reader

	failAt int64
	err    error
	// ReadAt is called from every worker.
	fetches atomic.Int64
}

func (f *fetchFailing) ReadAt(p []byte, off int64) (int, error) {
	if f.fetches.Add(1) == f.failAt {
		return 0, f.err
	}

	return f.Reader.ReadAt(p, off)
}

// TestContractIndexesThatDoNotRead: with workers, "a stream decodes in
// order, and so does a file with fewer than two blocks or one whose indexes
// do not read", "which is then refused as it is without workers". A reader
// with workers opens a file by fetching every stream's footer, index and
// header from the end. When one of those fetches fails, each in turn, of
// either of two streams, the file is read in order, where this input reads
// fine: to the data it reads to without workers, all of it, no stream left
// out, and the fetch that failed is nobody's error.
func TestContractIndexesThatDoNotRead(t *testing.T) {
	t.Parallel()

	data := cData(2400)
	o := refOptions{check: flagCRC32, dictCode: 20}
	errSource := errors.New("the fetch failed")

	for _, padding := range []int{0, 8} {
		file := refFile(
			padding,
			refStream(o, refBlocks(t, data[:1200], 400)),
			refStream(o, refBlocks(t, data[1200:], 400)),
		)

		whole := &fetchFailing{Reader: bytes.NewReader(file)}

		r, err := xz.NewReader(whole, xz.WithWorkers(4))
		if err != nil {
			t.Fatal(err)
		}

		// What a reader fetches before its first Read is what opens the
		// file: a footer, an index and a header for each stream at least.
		opening := whole.fetches.Load()
		if opening < 6 {
			t.Fatalf("padding %d: %d fetches to open two streams, want six at least", padding, opening)
		}

		_ = r.Close()

		for failAt := int64(1); failAt <= opening; failAt++ {
			in := &fetchFailing{Reader: bytes.NewReader(file), failAt: failAt, err: errSource}

			r, err = xz.NewReader(in, xz.WithWorkers(4))
			if err != nil {
				t.Errorf("padding %d, fetch %d of %d fails: NewReader: %v", padding, failAt, opening, err)

				continue
			}

			got, err := io.ReadAll(r)
			if err != nil || !bytes.Equal(got, data) {
				t.Errorf("padding %d, fetch %d of %d fails: %d bytes, %v; want the file's %d",
					padding, failAt, opening, len(got), err, len(data))
			}

			_ = r.Close()
		}
	}
}

// TestContractBlockHeaderSizes: "sizes that disagree" are ErrCorrupt. A
// block header that states a compressed or an uncompressed size its block
// does not have, under a valid header CRC-32 and with an index that tells
// the block's true sizes, is refused by the reference and by both readers,
// in the first block of a file and in a later one: an uncompressed size of
// zero for a block that holds data, one byte fewer than it holds and one
// more; a compressed size one byte fewer and one more.
func TestContractBlockHeaderSizes(t *testing.T) {
	t.Parallel()

	data := cData(120)
	o := refOptions{check: flagCRC32, sizes: true, dictCode: 20}
	blocks := []refBlock{rawBlock(data[:40]), rawBlock(data[40:80]), rawBlock(data[80:])}
	file := refStream(o, blocks)

	if got, err := refParse(file); err != nil || !bytes.Equal(got, data) {
		t.Fatalf("the reference refuses its own file: %v", err)
	}

	// Every block is its 12-byte header, the size byte, the flags, the two
	// sizes of one byte each, the filter and the CRC-32; then 44 bytes of
	// LZMA2 and the four of the check.
	const (
		headerLen  = 12
		blockLen   = headerLen + 44 + 4
		compressed = 2
		uncompress = 3
	)

	for block := range blocks {
		at := xz.HeaderLen + block*blockLen

		for name, lie := range map[string]struct {
			field int
			value byte
		}{
			"an uncompressed size of zero":  {uncompress, 0},
			"an uncompressed size one less": {uncompress, 39},
			"an uncompressed size one more": {uncompress, 41},
			"a compressed size one less":    {compressed, 43},
			"a compressed size one more":    {compressed, 45},
		} {
			bad := bytes.Clone(file)
			header := bad[at : at+headerLen]

			if header[compressed] != 44 || header[uncompress] != 40 {
				t.Fatalf("block %d: the header is not where the test takes it to be", block)
			}

			header[lie.field] = lie.value
			copy(header[headerLen-4:], refCRC32(header[:headerLen-4]))

			what := "block " + strconv.Itoa(block) + ", " + name

			if _, err := refParse(bad); err == nil {
				t.Fatalf("%s: the reference accepts the lie", what)
			}

			sequential, parallel := both(bad)

			if !errors.Is(sequential.err, xz.ErrCorrupt) {
				t.Errorf("%s, sequential: %d bytes, %v, want an error matching ErrCorrupt",
					what, len(sequential.data), sequential.err)
			}

			if !errors.Is(parallel.err, xz.ErrCorrupt) {
				t.Errorf("%s, parallel: %d bytes, %v, want an error matching ErrCorrupt",
					what, len(parallel.data), parallel.err)
			}
		}
	}
}
