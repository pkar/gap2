package aac

import "errors"

// ErrBadHuffman reports a codeword that is not present in the active book,
// which indicates a damaged bitstream.
var ErrBadHuffman = errors.New("aac: invalid Huffman codeword")

// Per-codebook structural facts for codebooks 1..11, indexed cb-1 (ISO/IEC
// 14496-3 section 4.6.2). dim is the tuple size, mod the base of the
// index-to-value decomposition, off the signed-value offset, and unsigned
// marks books whose magnitudes carry separate sign bits.
var (
	hcbDim      = [11]int{4, 4, 4, 4, 2, 2, 2, 2, 2, 2, 2}
	hcbMod      = [11]int{3, 3, 3, 3, 9, 9, 8, 8, 13, 13, 17}
	hcbOff      = [11]int{1, 1, 0, 0, 4, 4, 0, 0, 0, 0, 0}
	hcbUnsigned = [11]bool{false, false, true, true, false, false, true, true, true, true, true}
)

// huffBook is a Huffman codebook stored as a flat binary tree. Node k uses
// tree[2k] for a zero bit and tree[2k+1] for a one bit. A slot holds a
// child node index (> 0), a leaf (negative, encoding the codebook index as
// -idx-1), or 0 for an unreached path.
//
// fast resolves the first huffFastBits bits in one lookup. Most codewords are
// that short and decode without touching the tree; a longer one continues
// the walk from the node its prefix reaches.
type huffBook struct {
	tree []int32
	fast [1 << huffFastBits]huffEntry
}

const huffFastBits = 8

// huffEntry is one fast-table slot: a codeword of bits bits decoding to
// index value, or with bits 0 the tree node to continue from. Node 0 is the
// root, which no prefix leads back to, so a zero entry marks a prefix that
// is not in the book.
type huffEntry struct {
	value uint16
	bits  uint8
}

// spectralValues holds each spectral codebook's index-to-value decomposition
// (ISO/IEC 14496-3 section 4.6.3.3), so decoding a tuple costs no division.
var spectralValues [11][][4]int8

var (
	spectralBooks   [11]huffBook
	scalefactorBook huffBook
)

func init() {
	for cb := 0; cb < 11; cb++ {
		codes := make([]uint32, len(spectralCodes[cb]))
		for i, c := range spectralCodes[cb] {
			codes[i] = uint32(c)
		}
		spectralBooks[cb] = buildBook(codes, spectralBits[cb])
		spectralValues[cb] = make([][4]int8, len(codes))
		for i := range codes {
			idx := i
			for d := hcbDim[cb] - 1; d >= 0; d-- {
				spectralValues[cb][i][d] = int8(idx%hcbMod[cb] - hcbOff[cb])
				idx /= hcbMod[cb]
			}
		}
	}
	scalefactorBook = buildBook(scalefactorCodes[:], scalefactorBits[:])
}

// buildBook inserts each (codeword, length) pair MSB-first. The root is node
// 0, which no valid prefix can point back to, so 0 marks an unreached path.
func buildBook(codes []uint32, bits []uint8) huffBook {
	tree := make([]int32, 2)
	for i := range codes {
		cw, l := codes[i], int(bits[i])
		node := 0
		for b := l - 1; b >= 0; b-- {
			slot := 2*node + int((cw>>uint(b))&1)
			if b == 0 {
				tree[slot] = -(int32(i) + 1)
				break
			}
			if tree[slot] == 0 {
				tree[slot] = int32(len(tree) / 2)
				tree = append(tree, 0, 0)
			}
			node = int(tree[slot])
		}
	}
	book := huffBook{tree: tree}
	for prefix := range book.fast {
		node := 0
		for depth := 1; depth <= huffFastBits; depth++ {
			v := tree[2*node+prefix>>(huffFastBits-depth)&1]
			if v < 0 {
				book.fast[prefix] = huffEntry{value: uint16(-v - 1), bits: uint8(depth)}
				break
			}
			if v == 0 {
				break
			}
			if node = int(v); depth == huffFastBits {
				book.fast[prefix] = huffEntry{value: uint16(node)}
			}
		}
	}
	return book
}

// decode returns the index of the next codeword.
func (b *huffBook) decode(r *BitReader) (int, error) {
	word := r.peek()
	remaining := r.Remaining()
	e := b.fast[word>>(32-huffFastBits)]
	if e.bits != 0 {
		if remaining < int(e.bits) {
			return 0, ErrShortRead
		}
		r.pos += int(e.bits)
		return int(e.value), nil
	}
	// A longer codeword continues from the node its prefix reached, a bit at
	// a time; a prefix outside the book is walked from the root to find
	// where it leaves. The peeked word outlasts the longest codeword (19
	// bits), and its zero fill past the end of the data is never used.
	node, n := int(e.value), huffFastBits
	if node == 0 {
		n = 0
	}
	for ; n < 32; n++ {
		if n >= remaining {
			return 0, ErrShortRead
		}
		v := b.tree[2*node+int(word>>(31-uint(n))&1)]
		if v < 0 {
			r.pos += n + 1
			return int(-v - 1), nil
		}
		if v == 0 {
			break
		}
		node = int(v)
	}
	return 0, ErrBadHuffman
}

// decodeSpectral reads one codebook tuple into out[:dim], applying the
// index-to-value decomposition, sign bits for unsigned books, and codebook
// 11's escape sequence for magnitude 16.
func decodeSpectral(r *BitReader, cb int, out []int) error {
	if cb < 1 || cb > 11 {
		return ErrBadHuffman
	}
	idx, err := spectralBooks[cb-1].decode(r)
	if err != nil {
		return err
	}
	dim := hcbDim[cb-1]
	values := &spectralValues[cb-1][idx]
	for d := 0; d < dim; d++ {
		out[d] = int(values[d])
	}
	if !hcbUnsigned[cb-1] {
		return nil
	}
	// All nonzero sign bits precede codebook 11's escape magnitudes.
	var negative [4]bool
	for d := 0; d < dim; d++ {
		if out[d] != 0 {
			negative[d], err = r.ReadBit()
			if err != nil {
				return err
			}
		}
	}
	for d := 0; d < dim; d++ {
		if cb == 11 && out[d] == 16 {
			out[d], err = decodeEscape(r)
			if err != nil {
				return err
			}
		}
		if negative[d] {
			out[d] = -out[d]
		}
	}
	return nil
}

// decodeEscape reads codebook 11's escape word: N leading ones, a zero, then
// N+4 magnitude bits, giving 2^(N+4) + word. The escape is at most 13 bits
// (N <= 8), so magnitudes never exceed 8191 (ISO/IEC 14496-3 4.6.3.3).
func decodeEscape(r *BitReader) (int, error) {
	n := 0
	for {
		bit, err := r.ReadBit()
		if err != nil {
			return 0, err
		}
		if !bit {
			break
		}
		n++
		if n > 8 {
			return 0, ErrBadHuffman
		}
	}
	v, err := r.Read(n + 4)
	if err != nil {
		return 0, err
	}
	return (1 << uint(n+4)) + int(v), nil
}

// decodeScalefactor reads one DPCM scalefactor delta in [-60, 60].
func decodeScalefactor(r *BitReader) (int, error) {
	idx, err := scalefactorBook.decode(r)
	if err != nil {
		return 0, err
	}
	return idx - 60, nil
}
