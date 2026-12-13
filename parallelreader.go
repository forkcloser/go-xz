// Copyright 2026 Forkcloser. All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package xz

import (
	"bufio"
	"errors"
	"fmt"
	"hash"
	"io"
	"math"
	"runtime"
	"slices"
	"sync"
	"sync/atomic"
)

// A block decoder that panicked instead of returning.
var errDecodePanic = errors.New("xz: panic while decoding block")

// blockDesc describes the location of a single block inside the xz
// file, as derived from the stream indexes.
type blockDesc struct {
	// file offset of the block header
	offset int64
	// size of header, compressed data and check value, without padding
	unpaddedSize int64
	// size of the uncompressed block data
	uncompressedSize int64
	// constructor for the check of the containing stream
	newHash func() hash.Hash
}

// paddedSize returns the total size of the block in the file.
func (d *blockDesc) paddedSize() int64 {
	return d.unpaddedSize + int64(padLen(d.unpaddedSize))
}

// maxLZMA2Expansion bounds how far one byte of a block can expand. The
// smallest LZMA2 chunk that carries compressed data is six header bytes plus
// at least one data byte, and a chunk decodes to at most 2 MiB.
const maxLZMA2Expansion = (2 << 20) / 6

// checkUncompressedSize rejects index records whose uncompressed size cannot
// possibly be produced by a block of the recorded unpadded size. The decode
// buffer grows with the data actually produced rather than being sized from
// this number, so the check is not what keeps allocations bounded; it rejects
// the absurd records early, before any worker spends time on them.
func checkUncompressedSize(rec record) error {
	if rec.uncompressedSize > math.MaxInt {
		return corruptf(
			"xz: uncompressed size %d in index exceeds the address space",
			rec.uncompressedSize,
		)
	}

	limit := int64(math.MaxInt64)
	if rec.unpaddedSize <= math.MaxInt64/maxLZMA2Expansion {
		limit = rec.unpaddedSize * maxLZMA2Expansion
	}

	if rec.uncompressedSize > limit {
		return corruptf(
			"xz: uncompressed size %d in index exceeds the maximum %d "+
				"for a block of %d bytes",
			rec.uncompressedSize, limit, rec.unpaddedSize,
		)
	}

	return nil
}

// parallelReader decodes the blocks of an xz file concurrently. It
// requires random access to the input (io.ReaderAt) and its total size,
// because the block locations are read from the stream indexes at the
// end of each stream before any data is decoded. The decoded stream is
// presented in order through the io.Reader (or io.WriterTo) interface.
//
// Only files consisting of multiple blocks — as produced for example by
// xz with a block size limit or in multi-threaded mode, or by this
// package's writer with WithBlockSize — decode with real
// concurrency; a single-block file decodes on one worker. Memory in flight
// is a bounded number of uncompressed blocks, about twice the workers plus
// a few: the decoded queue, the block being read, and the buffer pool; and
// a dictionary under each worker, up to a block's size. The workers are as
// many as keep that within the reader's memory limit for the file's largest
// block.
//
// The parallelReader verifies the block checks, the block sizes against
// the index, and the header, footer and index checksums of every
// stream.
//
// Read and WriteTo must be called from one goroutine at a time. Close is the
// exception: it may be called from another goroutine to cancel a Read that is
// waiting on a block. It waits for the block each worker has in hand, so it
// does not return before an input that has stopped answering.
type parallelReader struct {
	opts options

	// dec holds everything the dispatcher and the workers touch. Those
	// goroutines must not reference the parallelReader itself: the cleanup
	// that stops them when a reader is abandoned without Close can only run
	// once the reader is unreachable, which it never becomes while a
	// goroutine stack still roots it.
	dec *parallelDecoder

	// cur is the block being read. The reading goroutine reads it without
	// the lock, and Close, on another goroutine, takes it away: hence the
	// atomic. It is set under the lock, see nextBlock.
	cur atomic.Pointer[[]byte]
	// Owned by the reading goroutine.
	curPos int

	// err and started are reachable from Close, which may run on another
	// goroutine, so the lock covers both: a Close that finds the workers
	// started waits for them, one that does not forbids their start.
	mu      sync.Mutex
	err     error
	started bool
}

// parallelDecoder is the part of the parallel reader that the dispatcher
// and the decode workers operate on.
type parallelDecoder struct {
	// opts is a copy: the decoder is the cleanup's argument, so it must not
	// reach the reader it is registered on.
	opts options

	xz     io.ReaderAt
	blocks []blockDesc

	// done is closed by Close, and by the first read error, to tell the
	// dispatcher and any waiting read to give up. It is created with the
	// reader rather than by start, so that Close cannot race with a first
	// Read that has not started the workers yet.
	done      chan struct{}
	closeOnce sync.Once
	// workers counts the worker goroutines, so Close can wait for the block
	// each has in hand: after Close returns, nothing reads the source.
	workers sync.WaitGroup

	queue   chan *blockWork
	jobs    chan *blockWork
	bufPool chan []byte

	// readBufSize is the per-worker read buffer size, set by start.
	readBufSize int
}

// blockResult is the outcome of decoding one block.
type blockResult struct {
	data []byte
	err  error
}

// blockWork is a unit of work handed to a decode worker. The result
// channel has capacity one, so a worker never blocks delivering.
type blockWork struct {
	d      blockDesc
	result chan blockResult
}

// Nothing in the format bounds a block, and a reader with workers holds
// blocks whole: without a limit, a file of a few hundred kilobytes makes
// its reader hold gigabytes. The limit is the caller's (WithMemoryLimit),
// and this one when the caller sets none: the same on every machine, since
// how much of a machine a reader may take is its program's to say.
const defaultMemoryLimit = 1 << 30

// memoryLimit is what a reader with o's workers may hold for its blocks.
func memoryLimit(o options) int64 {
	if o.set&optMemoryLimit != 0 {
		return o.memoryLimit
	}

	return defaultMemoryLimit
}

// affordable is how many of the workers asked for a file's blocks allow
// within limit: fewer than two when its largest block is too large for
// any. A reader with n workers holds up to 3n+6 times its largest block:
// n+2 blocks in flight, the one being read, n+3 spare buffers, and under
// each worker a dictionary that grows to what its block decodes to.
func affordable(blocks []blockDesc, workers int, limit int64) int {
	const (
		perWorker = 3
		spare     = 6
	)

	var largest int64
	for i := range blocks {
		largest = max(largest, blocks[i].uncompressedSize)
	}

	if largest == 0 {
		return workers
	}

	return int(min(int64(workers), (limit/largest-spare)/perWorker))
}

// newParallelReader creates a reader that decodes the blocks of the xz file
// in xz concurrently. It reads and verifies the stream headers, footers and
// indexes, but does not decode any block data yet.
func newParallelReader(xz io.ReaderAt, size int64, o options) (r *parallelReader, err error) {
	blocks, err := parseBlocks(xz, size)
	if err != nil {
		return nil, err
	}

	r = &parallelReader{
		opts: o,
		dec: &parallelDecoder{
			opts:   o,
			xz:     xz,
			blocks: blocks,
			done:   make(chan struct{}),
		},
	}
	// Workers and the dispatcher are goroutines, and goroutines are not
	// collected just because nothing references the reader that started them.
	// They reference only the decoder, so an abandoned reader does become
	// unreachable, and this cleanup then cancels them. Close is still the
	// documented way to release a reader early; this only keeps forgetting it
	// from leaking for the life of the process.
	runtime.AddCleanup(r, func(d *parallelDecoder) { d.stop() }, r.dec)

	return r, nil
}

// paddingScanBufSize is how much trailing padding is examined per read. Stream
// padding comes in groups of four zero bytes and can be arbitrarily long, so
// reading it four bytes at a time turns a large zero-padded file into millions
// of reads — one syscall each when the input is a file.
const paddingScanBufSize = 32 << 10

// skipStreamPadding walks backwards from pos over whole four-byte groups of
// zeros and returns the position of the first one, which is where the stream
// before the padding ends. A return of zero means everything up to pos was
// padding. pos must be a multiple of four.
//
// It reads one group first and doubles from there, up to buf: a stream with
// no padding after it, which is nearly every stream, costs four bytes, where
// a buffer's worth read for each made a file of many small streams cost a
// thousand times its size to open.
func skipStreamPadding(xz io.ReaderAt, pos int64, buf []byte) (int64, error) {
	for chunk := int64(4); pos >= 4; chunk = min(2*chunk, int64(len(buf))) {
		n := min(chunk, pos)
		n -= n % 4 // only whole groups, so the scan stays aligned

		p := buf[:n]
		// The caller vouched for pos bytes; fewer is the file cut short.
		if err := readFullAt(xz, p, pos-n); err != nil {
			return 0, err
		}

		i := len(p)
		for i >= 4 && allZeros(p[i-4:i]) {
			i -= 4
		}

		pos -= int64(len(p) - i)
		if i != 0 {
			return pos, nil
		}
	}

	return pos, nil
}

// readFullAt reads len(p) bytes at off. The caller has vouched that the file
// holds at least size bytes, so a short read is the file being shorter than
// claimed — truncation — rather than a legitimate end. An io.EOF alongside a
// full read, which io.ReaderAt permits, is not an error at all.
func readFullAt(xz io.ReaderAt, p []byte, off int64) error {
	n, err := xz.ReadAt(p, off)
	switch {
	case n == len(p):
		return nil
	case errors.Is(err, io.EOF):
		return io.ErrUnexpectedEOF
	case err == nil:
		return io.ErrShortBuffer
	}

	return err
}

// parseBlocks locates all blocks of the xz file by walking the streams
// backwards from the end of the file: footer, index, stream header.
// The header, footer and index checksums of every stream are verified.
// It returns the blocks in file order.
func parseBlocks(xz io.ReaderAt, size int64) (blocks []blockDesc, err error) {
	streams := make([][]blockDesc, 0, 1)
	scan := make([]byte, paddingScanBufSize)

	pos := size
	for pos > 0 {
		if pos%4 != 0 {
			return nil, corruptf("xz: file size not a multiple of four bytes")
		}

		if pos, err = skipStreamPadding(xz, pos, scan); err != nil {
			return nil, err
		}

		if pos == 0 {
			if len(streams) > 0 {
				// Padding is between streams or after the last; at the
				// start of the file it stands where a stream must be.
				return nil, corruptf("xz: stream padding before the first stream")
			}

			break
		}

		var (
			descs     []blockDesc
			headerPos int64
		)
		if descs, headerPos, err = parseStream(xz, pos); err != nil {
			return nil, err
		}

		streams = append(streams, descs)
		// The walk is backwards, so pos must strictly decrease for the loop to
		// terminate. That follows from the bounds in parseStream, but state it
		// here so termination is checkable locally and survives future edits.
		if headerPos >= pos {
			return nil, corruptf("xz: stream does not precede its index")
		}

		pos = headerPos
	}

	if len(streams) == 0 {
		return nil, corruptf("xz: no streams found")
	}

	return joinStreams(streams), nil
}

// parseStream reads the stream that ends at pos back to front: its footer,
// its index, and its header. It returns the stream's blocks and the position
// of its header.
func parseStream(xz io.ReaderAt, pos int64) (descs []blockDesc, headerPos int64, err error) {
	// footer
	if pos < HeaderLen+footerLen {
		return nil, 0, corruptf("xz: stream truncated")
	}

	fdata := make([]byte, footerLen)
	if err = readFullAt(xz, fdata, pos-footerLen); err != nil {
		return nil, 0, err
	}

	var f footer
	if err = f.UnmarshalBinary(fdata); err != nil {
		return nil, 0, err
	}

	// index
	indexStart := pos - footerLen - f.indexSize
	if indexStart < HeaderLen {
		return nil, 0, corruptf("xz: index size exceeds stream")
	}

	records, err := readStreamIndex(xz, indexStart, f.indexSize)
	if err != nil {
		return nil, 0, err
	}

	// stream header
	blocksLen, err := blocksLength(records, indexStart)
	if err != nil {
		return nil, 0, err
	}

	headerPos = indexStart - blocksLen - HeaderLen
	if headerPos < 0 {
		return nil, 0, corruptf("xz: blocks exceed stream size")
	}

	newHash, err := readStreamHeader(xz, headerPos, f.flags)
	if err != nil {
		return nil, 0, err
	}

	descs = make([]blockDesc, len(records))

	off := headerPos + HeaderLen
	for i, rec := range records {
		descs[i] = blockDesc{
			offset:           off,
			unpaddedSize:     rec.unpaddedSize,
			uncompressedSize: rec.uncompressedSize,
			newHash:          newHash,
		}
		off += descs[i].paddedSize()
	}

	return descs, headerPos, nil
}

// readStreamIndex reads the index of indexSize bytes at indexStart.
func readStreamIndex(xz io.ReaderAt, indexStart, indexSize int64) ([]record, error) {
	ir := bufio.NewReader(io.NewSectionReader(xz, indexStart, indexSize))

	c, err := ir.ReadByte()
	if err != nil {
		return nil, indexEOF(err)
	}

	if c != 0 {
		return nil, corruptf("xz: index indicator missing")
	}
	// The records are only read incrementally, so a hostile count is
	// bounded by the index bytes present — but every two bytes of index
	// become a record, and later a block descriptor, before the per-record
	// bounds below reject them. A block occupies at least minBlockSize
	// bytes of the stream, so the stream itself bounds how many records
	// can be genuine; reject a count past that before reading any.
	records, n, err := readIndexBody(ir, -1, int((indexStart-HeaderLen)/minBlockSize))
	if err != nil {
		return nil, indexEOF(err)
	}

	if n+1 != indexSize {
		return nil, corruptf("xz: index size does not match footer")
	}

	return records, nil
}

// blocksLength sums the padded sizes of the blocks the records describe.
//
// The blocks have to fit between the stream header and the index, so every
// partial sum is bounded by indexStart. Accumulating without that bound lets
// a hostile index wrap the sum negative, which puts the header position at or
// above the stream's end and makes parseBlocks re-parse the same footer
// forever.
func blocksLength(records []record, indexStart int64) (int64, error) {
	var blocksLen int64

	for _, rec := range records {
		if rec.unpaddedSize <= 0 {
			return 0, corruptf("xz: invalid unpadded size in index")
		}

		if err := checkUncompressedSize(rec); err != nil {
			return 0, err
		}
		// remaining is in [0, indexStart], so neither comparison can
		// overflow, and the first one keeps the addition in range.
		remaining := indexStart - blocksLen
		if rec.unpaddedSize > remaining {
			return 0, corruptf("xz: blocks exceed stream size")
		}

		padded := rec.unpaddedSize + int64(padLen(rec.unpaddedSize))
		if padded > remaining {
			return 0, corruptf("xz: blocks exceed stream size")
		}

		blocksLen += padded
	}

	return blocksLen, nil
}

// readStreamHeader reads the stream header at headerPos, checks its flags
// against the footer's, and returns the constructor of the stream's check.
func readStreamHeader(xz io.ReaderAt, headerPos int64, flags byte) (func() hash.Hash, error) {
	hdata := make([]byte, HeaderLen)
	if err := readFullAt(xz, hdata, headerPos); err != nil {
		return nil, err
	}

	var h header
	if err := h.UnmarshalBinary(hdata); err != nil {
		return nil, err
	}

	if h.flags != flags {
		return nil, corruptf("xz: stream header and footer flags differ")
	}

	return newHashFunc(h.flags)
}

// joinStreams lays the streams, found back to front, out front to back.
func joinStreams(streams [][]blockDesc) []blockDesc {
	var blocks []blockDesc

	for _, stream := range slices.Backward(streams) {
		blocks = append(blocks, stream...)
	}

	return blocks
}

// indexEOF converts an EOF met while parsing the index into corruption: the
// index is read through a section reader sized from the footer, so running
// out of bytes means the index's own record count disagrees with its size.
// Left bare, the EOF matched neither sentinel.
func indexEOF(err error) error {
	if errors.Is(err, io.EOF) {
		return corruptf("xz: index ends before its records do")
	}

	return err
}

// errReaderClosed is returned by Read after Close has been called. It matches
// ErrClosed so callers can recognise it without comparing message text.
var errReaderClosed = &kindError{
	msg:  "xz: reader is closed",
	kind: ErrClosed,
}

// start launches the dispatcher and the decode workers. The queue
// capacity bounds the number of blocks in flight (decoding or decoded
// but not yet consumed) and thereby the memory use.
func (d *parallelDecoder) start(workers int) {
	// Each worker reads its block through one reusable buffered reader.
	// Size it for the largest block of the file rather than always taking
	// the maximum: for a file of small blocks the fixed size would make the
	// read buffer several times the block it reads.
	d.readBufSize = 1 << 10 //nolint:mnd // 1 KiB, the smallest read buffer a worker starts with
	for i := range d.blocks {
		if p := d.blocks[i].paddedSize(); p > int64(d.readBufSize) {
			d.readBufSize = int(min(p, blockReadBufSize))
			if d.readBufSize == blockReadBufSize {
				break
			}
		}
	}

	d.queue = make(chan *blockWork, workers+2)
	d.jobs = make(chan *blockWork)

	d.bufPool = make(chan []byte, cap(d.queue)+1)

	d.workers.Add(workers)

	for range workers {
		go d.worker()
	}

	go d.dispatch()
}

// dispatch feeds the blocks to the workers in file order. Admission to
// the ordered queue (bounded capacity) throttles how many blocks are in
// flight.
func (d *parallelDecoder) dispatch() {
	// jobs closes on every exit path, so the workers finish. queue closes
	// only once every block was handed over: a closed queue is the end of
	// the stream, and a cancelled reader must never take it for one.
	defer close(d.jobs)

	for i := range d.blocks {
		w := &blockWork{
			d:      d.blocks[i],
			result: make(chan blockResult, 1),
		}
		select {
		case d.queue <- w:
		case <-d.done:
			return
		}

		select {
		case d.jobs <- w:
		case <-d.done:
			return
		}
	}

	close(d.queue)
}

// workerScratch is the per-worker reusable decode machinery: the buffered
// reader over the block's section of the file and the LZMA2 reader with its
// decoder state and dictionary, reset per block rather than rebuilt.
type workerScratch struct {
	xr  *bufio.Reader
	lz  lzma2Cache
	hdr [maxBlockHeaderLen]byte
}

// worker decodes blocks until the job channel is closed. The scratch is
// created on the first job, so a worker that never receives one — more
// workers than blocks — allocates nothing.
func (d *parallelDecoder) worker() {
	defer d.workers.Done()

	var s *workerScratch
	for w := range d.jobs {
		if s == nil {
			s = &workerScratch{xr: bufio.NewReaderSize(nil, d.readBufSize)}
		}

		w.result <- d.decodeOne(&w.d, s)
	}
}

// decodeOne decodes a single block and reports the outcome. A panic raised
// while decoding attacker-controlled data is converted into an error: the
// worker runs on a goroutine the caller does not own, so an escaping panic
// would abort the process with no way for the caller to recover.
func (d *parallelDecoder) decodeOne(bd *blockDesc, s *workerScratch) (res blockResult) {
	var buf []byte

	defer func() {
		if v := recover(); v != nil {
			d.putBuf(buf)

			s.lz.r = nil
			res = blockResult{err: fmt.Errorf("%w at offset %d: %v", errDecodePanic, bd.offset, v)}
		}
	}()

	data, err := d.decodeBlock(bd, &buf, s)
	if err != nil {
		d.putBuf(buf)
		// A decode that went wrong ends the whole read, and the reader it
		// went wrong in is not worth reasoning about; drop it rather than
		// reuse it.
		s.lz.r = nil

		return blockResult{err: err}
	}

	return blockResult{data: data}
}

// getBuf returns a decode buffer of length n, reusing a pooled buffer
// if one of sufficient capacity is available. A pooled buffer too small
// for the request is dropped, not put back: block sizes change between
// streams, and a pool that kept the old size would hand it out and take
// it back on every request without ever using it.
func (d *parallelDecoder) getBuf(n int) []byte {
	select {
	case b := <-d.bufPool:
		if cap(b) >= n {
			return b[:n]
		}
	default:
	}

	return make([]byte, n)
}

// putBuf returns a buffer to the pool, dropping it if the pool is full.
func (d *parallelDecoder) putBuf(b []byte) {
	if b == nil {
		return
	}

	select {
	case d.bufPool <- b:
	default:
	}
}

// dropPool empties the buffer pool.
func (d *parallelDecoder) dropPool() {
	for {
		select {
		case <-d.bufPool:
		default:
			return
		}
	}
}

// release drops the decoded blocks the decoder still has, queued for a
// reader that will not take them or pooled. It is for a decoder that was
// started and whose workers have stopped: the dispatcher stops before they
// do, so nothing adds to the queue any more.
func (d *parallelDecoder) release() {
	for more := true; more; {
		select {
		case _, more = <-d.queue:
		default:
			more = false
		}
	}

	d.dropPool()
}

// blockReadBufSize is the size of the buffered reader each worker
// places over its section of the file to batch the small reads of the
// block and chunk headers.
const blockReadBufSize = 256 << 10

// initialBlockBufSize caps the decode buffer a block gets before it has
// produced anything. The uncompressed size in the index is attacker
// controlled, and checkUncompressedSize still admits sizes about 350,000
// times the input, so sizing a buffer from it up front would let a few
// kilobytes of index demand gigabytes. Growing with the bytes actually
// decoded keeps the allocation proportional to real output.
const initialBlockBufSize = 1 << 20

// decodeBlock decodes a single block and returns its data. The buffer
// grows with the decoded data, up to the uncompressed size the index
// declares for the block; *bufp always holds the current buffer so the
// caller can recycle it whether decoding succeeds, fails or panics.
// decodeBlock verifies the block check and that header, compressed size
// and uncompressed size agree with the index record.
//
//nolint:gocognit // one block's header, data and sizes, each failure classified in place
func (d *parallelDecoder) decodeBlock(bd *blockDesc, bufp *[]byte, s *workerScratch) ([]byte, error) {
	sr := io.NewSectionReader(d.xz, bd.offset, bd.paddedSize())
	s.xr.Reset(sr)

	h, hlen, err := readBlockHeader(s.xr, &s.hdr)
	if err != nil {
		// The offset came from the index, which promised a block here;
		// the index indicator instead means the index and the block area
		// disagree, which is corruption, not the end of the blocks it is
		// for the sequential reader.
		if errors.Is(err, errIndexIndicator) {
			return nil, corruptf("xz: index indicator where the index places block at offset %d", bd.offset)
		}
		// The section reader ends where the index says the block ends,
		// so running out of bytes inside the header is a header claiming
		// more than the block holds, never the end of the stream.
		if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
			return nil, corruptf("xz: block header at offset %d runs past the end of the block", bd.offset)
		}

		return nil, err
	}

	br, err := d.opts.newBlockReader(s.xr, h, hlen, bd.newHash(), &s.lz)
	if err != nil {
		return nil, err
	}

	total := int(bd.uncompressedSize)
	buf := d.getBuf(min(total, initialBlockBufSize))

	*bufp = buf

	for n := 0; ; {
		// Not io.ReadFull, which turns the block's own end into the
		// error a cut input gives.
		for n < len(buf) && err == nil {
			var k int

			k, err = br.Read(buf[n:])
			n += k
		}

		if err != nil {
			return nil, blockEnd(err, sr, bd)
		}

		if n == total {
			break
		}

		if next := min(total, 2*len(buf)); cap(buf) >= next {
			buf = buf[:next]
		} else {
			b := make([]byte, next)
			copy(b, buf)
			buf = b
		}

		*bufp = buf
	}
	// The block must end exactly here; the final Read triggers the
	// padding and check verification in the block reader.
	var tmp [1]byte

	n, err := br.Read(tmp[:])
	if n != 0 || err == nil {
		return nil, corruptf("xz: block longer than index record")
	}

	if !errors.Is(err, io.EOF) {
		return nil, blockEnd(err, sr, bd)
	}

	if br.record() != (record{bd.unpaddedSize, bd.uncompressedSize}) {
		return nil, corruptf("xz: block sizes do not match index record")
	}

	return buf, nil
}

// blockEnd classifies a block that ended before the size its index record
// gives it. The block is read through a section of the file that ends where
// the record says the block does, so a block that ends first, or that runs
// out of the section, disagrees with its record: corruption, in a file that
// is all there. Only a source serving less than the section is cut short.
func blockEnd(err error, sr *io.SectionReader, bd *blockDesc) error {
	switch {
	case errors.Is(err, io.EOF):
		return corruptf("xz: block at offset %d is shorter than its index record", bd.offset)
	case errors.Is(err, io.ErrUnexpectedEOF):
		if pos, serr := sr.Seek(0, io.SeekCurrent); serr == nil && pos == sr.Size() {
			return corruptf("xz: block at offset %d is longer than its index record", bd.offset)
		}
	}

	return err
}

// Read reads the uncompressed data stream. The blocks are decoded
// concurrently but delivered in order.
func (r *parallelReader) Read(p []byte) (n int, err error) {
	if err = r.begin(); err != nil {
		return 0, err
	}

	// One look at the block for each stretch of it: a Close on another
	// goroutine takes the reader's away at any time, and the position is
	// within the block that was looked at.
	cur := r.block()

	for n < len(p) {
		if r.curPos >= len(cur) {
			if err = r.nextBlock(); err != nil {
				if !errors.Is(err, io.EOF) {
					r.dec.stop()
				}

				return n, r.setErr(err)
			}

			cur = r.block()

			continue
		}

		k := copy(p[n:], cur[r.curPos:])
		n += k
		r.curPos += k
	}

	return n, nil
}

// WriteTo writes the whole remaining uncompressed data stream to w. It
// avoids the intermediate copy of the Read interface by handing the
// decoded block buffers directly to the writer.
func (r *parallelReader) WriteTo(w io.Writer) (n int64, err error) {
	// An exhausted reader has nothing left to write, which is success, not
	// failure: io.Copy does not report io.EOF for an ordinary reader, and a
	// caller checking err would otherwise see a fully drained stream as an
	// error.
	if err = r.begin(); err != nil {
		if errors.Is(err, io.EOF) {
			return 0, nil
		}

		return 0, err
	}

	// One look at the block for each stretch of it, as in Read.
	cur := r.block()

	for {
		if r.curPos >= len(cur) {
			if err = r.nextBlock(); err != nil {
				if errors.Is(err, io.EOF) {
					// Record EOF so later calls stay consistent, but
					// report success: WriterTo stops at EOF, it does
					// not fail at it.
					_ = r.setErr(err)
					return n, nil
				}

				r.dec.stop()

				return n, r.setErr(err)
			}

			cur = r.block()

			continue
		}

		k, err := w.Write(cur[r.curPos:])
		n += int64(k)

		r.curPos += k
		if err != nil {
			r.dec.stop()
			return n, r.setErr(err)
		}
	}
}

// stop cancels the dispatcher and releases any waiting read. The workers
// finish the block in hand and exit once the dispatcher closes the job
// channel.
func (d *parallelDecoder) stop() {
	d.closeOnce.Do(func() { close(d.done) })
}

// Close stops the background workers and returns once they have stopped:
// each finishes the block it has in hand, so Close may take the time of
// one block, and after it returns nothing reads the source. It must be
// called when the reader is abandoned before io.EOF was reached, and may be
// called after; the error is always nil.
//
// Unlike Read and WriteTo, Close may be called from another goroutine, and
// doing so cancels a read that is waiting on a block. A reader that already
// reached io.EOF keeps reporting io.EOF rather than the close.
//
// A closed reader holds none of the blocks it decoded, however long its
// program keeps it; one closed under a Read or a WriteTo, once that call
// has returned.
func (r *parallelReader) Close() error {
	r.dec.stop()

	r.mu.Lock()
	// Only takes effect if the reader was not already finished or failed.
	if r.err == nil {
		r.err = errReaderClosed
	}

	// With the error set under the same lock, nextBlock sets no other.
	r.cur.Store(nil)

	started := r.started
	r.mu.Unlock()

	// The workers were started under the same lock, so their count was
	// added before this wait, as the WaitGroup requires; a reader closed
	// before its first read starts none.
	if started {
		r.dec.workers.Wait()
		r.dec.release()
	}

	return nil
}

// block is the block being read, empty when there is none.
func (r *parallelReader) block() []byte {
	if cur := r.cur.Load(); cur != nil {
		return *cur
	}

	return nil
}

// nextBlock retires the current buffer and blocks until the next
// decoded block is available. It returns io.EOF after the last block.
// It gives up if the reader is cancelled: a cancelled dispatcher can leave a
// block queued that no worker will ever report on, so both receives have to
// watch done rather than only the queue.
func (r *parallelReader) nextBlock() error {
	// Under the lock, so that the buffer is in the pool before a Close
	// empties it, or was taken away by that Close and is not put there.
	r.mu.Lock()
	if retired := r.cur.Swap(nil); retired != nil {
		r.dec.putBuf(*retired)
	}
	r.mu.Unlock()

	r.curPos = 0

	var w *blockWork

	select {
	case queued, ok := <-r.dec.queue:
		if !ok {
			// Every block was delivered: no worker has a buffer to return.
			r.dec.dropPool()

			return io.EOF
		}

		w = queued
	case <-r.dec.done:
		return errReaderClosed
	}

	select {
	case res := <-w.result:
		if res.err != nil {
			// The end of the stream is the closed queue above, never a
			// block result: a worker reporting io.EOF found its block cut
			// short. Say so rather than let Read take it for a clean end.
			if errors.Is(res.err, io.EOF) && !errors.Is(res.err, io.ErrUnexpectedEOF) {
				return io.ErrUnexpectedEOF
			}

			return res.err
		}

		// A reader closed since it began waiting holds no block: the
		// receive above may win over done.
		r.mu.Lock()
		defer r.mu.Unlock()

		if r.err != nil {
			return r.err
		}

		r.cur.Store(&res.data)

		return nil
	case <-r.dec.done:
		return errReaderClosed
	}
}

// begin returns the error the reader is in, or starts the dispatcher and
// the decode workers on the first call. Starting and Close's check of
// whether anything started share the lock, so a Close from another
// goroutine either finds the workers to wait for or forbids their start.
func (r *parallelReader) begin() error {
	r.mu.Lock()
	defer r.mu.Unlock()

	if r.err != nil {
		return r.err
	}

	if r.started {
		return nil
	}

	r.started = true
	r.dec.start(r.opts.workers)

	return nil
}

// setErr records the first error the reader saw and returns the error it will
// report from here on. Later errors do not displace the first, so the reason a
// stream stopped stays stable across calls.
func (r *parallelReader) setErr(err error) error {
	r.mu.Lock()
	defer r.mu.Unlock()

	if r.err == nil {
		r.err = err
	}

	return r.err
}
