package scionic

import (
	"crypto/sha256"
	"encoding/binary"
)

// Content-defined chunking (FastCDC, Xia et al. 2016):
//
//   - fastcdc-v1 (standard default): 512 KiB min, 2 MiB target, 8 MiB max.
//     Use this by default so files deduplicate uniformly across the network.
//   - fastcdc-256k-v1 (backup for poor or constrained connections): 64 KiB
//     min, 256 KiB target, 2 MiB max. Shares the exact same frozen gear table
//     as fastcdc-v1 with MIN and TARGET 8x smaller and MAX 4x smaller.
//
// The Rust library's code and the vectors under spec/fastcdc-vectors and
// spec/fastcdc-256k-vectors define their exact bytes, and this file is held
// to them.
//
// Every constant here is frozen. A change to a size, a mask, a gear entry or
// the boundary loop would be another way of chunking under another name,
// never a change to an existing one: two builders give the same file the same
// hash only when both cut at the same bytes.
const (
	// FastCDCMinSize is the floor below which no boundary is looked for: the
	// first FastCDCMinSize bytes of a chunk are not hashed at all. Every chunk
	// but a file's last is therefore at least FastCDCMinSize + 1 bytes.
	FastCDCMinSize = 512 * 1024
	// FastCDCTargetSize is where the strict mask gives way to the loose one,
	// which squeezes the sizes of chunks toward this size.
	FastCDCTargetSize = 2048 * 1024
	// FastCDCMaxSize is where a chunk is cut whatever its bytes are.
	FastCDCMaxSize = 8192 * 1024
	// FastCDCStrictMask selects the top 23 bits of the rolling hash. It
	// judges positions before FastCDCTargetSize.
	FastCDCStrictMask uint64 = 0xFFFF_FE00_0000_0000
	// FastCDCLooseMask selects the top 19 bits. It judges positions at or
	// after FastCDCTargetSize.
	FastCDCLooseMask uint64 = 0xFFFF_E000_0000_0000

	// FastCDC256kMinSize is the cut-point skipping floor for fastcdc-256k-v1
	// (backup profile for poor connections): 64 KiB. Interior chunks are at
	// least 65,537 bytes.
	FastCDC256kMinSize = 64 * 1024
	// FastCDC256kTargetSize is the normalization switch for fastcdc-256k-v1:
	// 256 KiB.
	FastCDC256kTargetSize = 256 * 1024
	// FastCDC256kMaxSize is the forced-cut ceiling for fastcdc-256k-v1: 2 MiB.
	FastCDC256kMaxSize = 2048 * 1024
	// FastCDC256kStrictMask selects the top 20 bits of the rolling hash
	// (boundary <=> h < 2^44) before FastCDC256kTargetSize.
	FastCDC256kStrictMask uint64 = 0xFFFF_F000_0000_0000
	// FastCDC256kLooseMask selects the top 16 bits of the rolling hash
	// (boundary <=> h < 2^48) at or after FastCDC256kTargetSize.
	FastCDC256kLooseMask uint64 = 0xFFFF_0000_0000_0000

	// FastCDCGearSeedPrefix is what the gear table is made from: entry i is
	// the first 8 bytes, big-endian, of SHA-256(prefix + the byte i). Both
	// fastcdc-v1 and fastcdc-256k-v1 share this frozen gear table.
	FastCDCGearSeedPrefix = "scionic-fastcdc-v1:gear:"
)

// fastcdcGear is the frozen fastcdc-v1 gear table, made from
// FastCDCGearSeedPrefix when the package starts.
var fastcdcGear = func() (gear [256]uint64) {
	message := append([]byte(FastCDCGearSeedPrefix), 0)
	for value := range gear {
		message[len(message)-1] = byte(value)
		digest := sha256.Sum256(message)
		gear[value] = binary.BigEndian.Uint64(digest[:8])
	}
	return gear
}()

// fastcdcBoundary gives the length of the next chunk cut from data. The
// caller makes sure that data is at least FastCDCMaxSize bytes long, or ends
// where the file ends. Then the answer is final: where a chunk ends never
// depends on bytes past the forced maximum.
//
// The rule, one byte a step: the rolling hash starts at zero for every
// chunk, bytes [0, FastCDCMinSize) are passed over without hashing, each
// later byte b turns the hash h into (h << 1) + G[b] in wrapping 64-bit
// arithmetic, and the first byte index i whose hash has no bit of the mask
// set cuts after that byte, at length i + 1. The strict mask judges indexes
// below FastCDCTargetSize, and the loose mask the ones from it on. This
// function gives exactly that, with four hashes at work side by side. The
// tests hold it against the one-byte loop.
func fastcdcBoundaryProfile(data []byte, minSize, targetSize, maxSize int, strictMask, looseMask uint64) int {
	length := len(data)
	if length <= minSize {
		return length
	}
	limit := min(length, maxSize)
	normal := min(targetSize, limit)
	var hash uint64
	if cut, found := fastcdcScan(data, minSize, normal, strictMask, &hash); found {
		return cut
	}
	if cut, found := fastcdcScan(data, normal, limit, looseMask, &hash); found {
		return cut
	}
	return limit
}

func fastcdcBoundary(data []byte) int {
	return fastcdcBoundaryProfile(data, FastCDCMinSize, FastCDCTargetSize, FastCDCMaxSize, FastCDCStrictMask, FastCDCLooseMask)
}

func fastcdc256kBoundary(data []byte) int {
	return fastcdcBoundaryProfile(data, FastCDC256kMinSize, FastCDC256kTargetSize, FastCDC256kMaxSize, FastCDC256kStrictMask, FastCDC256kLooseMask)
}

const (
	// gearWindow is how many bytes a hash remembers. Every step shifts it
	// one bit to the left, so a byte has left it for good 64 steps later.
	gearWindow = 64
	// gearStride is how many bytes each of the four hashes rolls over in a
	// round.
	gearStride = 4096
)

// fastcdcScan rolls the hash over data[from:to], and gives the length that
// the first matching byte cuts at. Without a match, the hash is left as it
// is after byte to-1.
//
// One hash can take a byte only when it is done with the byte before, and
// that wait is what bounds a plain loop. So four stretches that follow one
// another are rolled over side by side, a byte of each in turn. The first
// hash carries on from where it was. Each of the others starts 64 bytes
// before its own stretch, which is all a hash remembers, so it holds what a
// single hash would hold there. When any of the four matches, the first one
// goes on alone to the first match in the order of the bytes.
//
// from is at least FastCDCMinSize, where hashing begins: a stretch that is
// not the first one always has 64 hashed bytes before it.
func fastcdcScan(data []byte, from, to int, mask uint64, state *uint64) (int, bool) {
	gear := &fastcdcGear

	hash := *state
	at := from
	for to-at >= 4*gearStride {
		// One block of four stretches, read through one pointer: the four
		// hashes and what they need then fit into the machine's registers.
		block := (*[4 * gearStride]byte)(data[at:])
		h0 := hash
		var h1, h2, h3 uint64
		for _, value := range block[gearStride-gearWindow : gearStride] {
			h1 = h1<<1 + gear[value]
		}
		for _, value := range block[2*gearStride-gearWindow : 2*gearStride] {
			h2 = h2<<1 + gear[value]
		}
		for _, value := range block[3*gearStride-gearWindow : 3*gearStride] {
			h3 = h3<<1 + gear[value]
		}
		// Two bytes of each stretch a round, so that the loop's own counting
		// is a smaller part of the work. gearStride is even.
		steps := 0
		for step := 0; step < gearStride-1; step += 2 {
			h0 = h0<<1 + gear[block[step]]
			h1 = h1<<1 + gear[block[step+gearStride]]
			h2 = h2<<1 + gear[block[step+2*gearStride]]
			h3 = h3<<1 + gear[block[step+3*gearStride]]
			if h0&mask == 0 || h1&mask == 0 || h2&mask == 0 || h3&mask == 0 {
				steps = step + 1
				break
			}
			h0 = h0<<1 + gear[block[step+1]]
			h1 = h1<<1 + gear[block[step+gearStride+1]]
			h2 = h2<<1 + gear[block[step+2*gearStride+1]]
			h3 = h3<<1 + gear[block[step+3*gearStride+1]]
			if h0&mask == 0 || h1&mask == 0 || h2&mask == 0 || h3&mask == 0 {
				steps = step + 2
				break
			}
		}
		if steps != 0 {
			if h0&mask == 0 {
				return at + steps, true
			}
			// A later stretch matched. An earlier byte may match too, so
			// the first hash goes on alone, and stops at the first match
			// there is.
			hash = h0
			at += steps
			break
		}
		hash = h3
		at += 4 * gearStride
	}
	for _, value := range data[at:to] {
		hash = hash<<1 + gear[value]
		at++
		if hash&mask == 0 {
			return at, true
		}
	}
	*state = hash
	return 0, false
}

func fastcdcBoundaryPlainProfile(data []byte, minSize, targetSize, maxSize int, strictMask, looseMask uint64) int {
	length := len(data)
	if length <= minSize {
		return length
	}
	limit := min(length, maxSize)
	normal := min(targetSize, limit)
	var hash uint64
	for at := minSize; at < normal; at++ {
		hash = hash<<1 + fastcdcGear[data[at]]
		if hash&strictMask == 0 {
			return at + 1
		}
	}
	for at := normal; at < limit; at++ {
		hash = hash<<1 + fastcdcGear[data[at]]
		if hash&looseMask == 0 {
			return at + 1
		}
	}
	return limit
}

// fastcdcBoundaryPlain is the rule as it is written down, one byte a step.
// The tests hold fastcdcBoundary to it.
func fastcdcBoundaryPlain(data []byte) int {
	return fastcdcBoundaryPlainProfile(data, FastCDCMinSize, FastCDCTargetSize, FastCDCMaxSize, FastCDCStrictMask, FastCDCLooseMask)
}

func fastcdc256kBoundaryPlain(data []byte) int {
	return fastcdcBoundaryPlainProfile(data, FastCDC256kMinSize, FastCDC256kTargetSize, FastCDC256kMaxSize, FastCDC256kStrictMask, FastCDC256kLooseMask)
}

// Cut cuts data into chunks. The chunks are parts of data, in order, and
// nothing is copied. No bytes give no chunks.
//
// A caller that holds a file in memory cuts it with this, so that every
// builder cuts the same bytes at the same places.
func (c Chunking) Cut(data []byte) [][]byte {
	switch c.kind {
	case chunkingFixed:
		if c.fixed == 0 {
			return nil
		}
		size := int(c.fixed)
		chunks := make([][]byte, 0, len(data)/size+1)
		for len(data) > 0 {
			cut := min(len(data), size)
			chunks = append(chunks, data[:cut:cut])
			data = data[cut:]
		}
		return chunks
	case chunkingFastCDC256kV1:
		chunks := make([][]byte, 0, len(data)/FastCDC256kTargetSize+1)
		for len(data) > 0 {
			cut := fastcdc256kBoundary(data)
			chunks = append(chunks, data[:cut:cut])
			data = data[cut:]
		}
		return chunks
	default:
		chunks := make([][]byte, 0, len(data)/FastCDCTargetSize+1)
		for len(data) > 0 {
			cut := fastcdcBoundary(data)
			chunks = append(chunks, data[:cut:cut])
			data = data[cut:]
		}
		return chunks
	}
}

const (
	// windowStart is what a chunker's window holds when it starts on its
	// first stream. The window grows only as a stream turns out to be
	// longer, so a small file never costs a large window.
	windowStart = 64 * 1024
	// fixedChunksAtATime is the most chunks of a fixed size that are handed
	// on at a time.
	fixedChunksAtATime = 1024
)

// streamChunker cuts a stream into chunks, holding a window of it and no
// more. One chunker serves many files, one after another, with the same
// window.
type streamChunker struct {
	window []byte
}

// grow makes the window longer: twice as long, and never longer than room.
func (c *streamChunker) grow(room int) {
	length := min(max(len(c.window)*2, windowStart), room)
	if length > len(c.window) {
		longer := make([]byte, length)
		copy(longer, c.window)
		c.window = longer
	}
}

// cut reads with read until it gives no more bytes, and hands the chunks to
// onChunks in order: each time, all the chunks that the window holds whole.
// The chunks are lent only for the call.
//
// room is the most bytes the window may hold. It always holds one chunk of
// the longest kind; with more room, more chunks are handed on at a time, and
// fewer bytes are moved to make room for the next ones.
//
// read gives how many bytes it put into the buffer, and zero when the
// stream has ended.
//
// The windowing rule: where a chunk ends is settled only once the window
// holds FastCDCMaxSize bytes from the chunk's start, or the input has
// ended. That is what makes chunking a stream the same as chunking the whole
// of it at once.
func (c *streamChunker) cut(
	chunking Chunking,
	room int,
	read func(buffer []byte) (int, error),
	onChunks func(chunks [][]byte) error,
) error {
	var longest int
	switch chunking.kind {
	case chunkingFixed:
		longest = int(chunking.fixed)
		most := longest * fixedChunksAtATime
		room = max(min(room, most), longest)
	case chunkingFastCDC256kV1:
		longest = FastCDC256kMaxSize
		room = max(room, FastCDC256kMaxSize)
	default:
		longest = FastCDCMaxSize
		room = max(room, FastCDCMaxSize)
	}
	filled := 0
	ended := false
	var chunks [][]byte
	for {
		for !ended && filled < room {
			if filled == len(c.window) {
				c.grow(room)
			}
			end := min(len(c.window), room)
			count, err := read(c.window[filled:end])
			if err != nil {
				return err
			}
			if count < 0 || count > end-filled {
				return invariant("a reader gave more bytes than it was asked for")
			}
			if count == 0 {
				ended = true
			} else {
				filled += count
			}
		}
		window := c.window[:filled]
		chunks = chunks[:0]
		start := 0
		for start < filled {
			rest := window[start:]
			if !ended && len(rest) < longest {
				break // not settled: fill the window again first
			}
			var cut int
			switch chunking.kind {
			case chunkingFixed:
				cut = min(len(rest), longest)
			case chunkingFastCDC256kV1:
				cut = fastcdc256kBoundary(rest)
			default:
				cut = fastcdcBoundary(rest)
			}
			chunks = append(chunks, rest[:cut:cut])
			start += cut
		}
		if len(chunks) != 0 {
			if err := onChunks(chunks); err != nil {
				return err
			}
		}
		copy(c.window, window[start:])
		filled -= start
		if ended && filled == 0 {
			return nil
		}
	}
}
