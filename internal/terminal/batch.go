package terminal

import (
	"bytes"
	"unicode/utf8"
)

const (
	maxBatch    = 64 << 10
	maxHoldBack = 4 << 10
	esc         = 0x1b
	bel         = 0x07
)

// batcher collects PTY output and hands it out as strings that end on a
// UTF-8 and escape-sequence boundary, without shell-integration sequences.
type batcher struct{ buf []byte }

func (b *batcher) add(p []byte) { b.buf = append(b.buf, p...) }

func (b *batcher) len() int { return len(b.buf) }

// take returns the ready output in pieces of at most maxBatch bytes. Unless
// final, it keeps back an incomplete sequence at the end, up to maxHoldBack.
func (b *batcher) take(final bool) []string {
	if len(b.buf) == 0 {
		return nil
	}
	ready := len(b.buf)
	if !final {
		if hold := len(b.buf) - incompleteTail(b.buf); hold > 0 && hold <= maxHoldBack {
			ready -= hold
		}
	}
	if ready == 0 {
		return nil
	}
	out := stripShellIntegration(b.buf[:ready])
	b.buf = append(b.buf[:0:0], b.buf[ready:]...)
	var pieces []string
	for len(out) > 0 {
		n := min(len(out), maxBatch)
		for n < len(out) && n > 0 && !utf8.RuneStart(out[n]) {
			n--
		}
		if n == 0 {
			n = min(len(out), maxBatch)
		}
		pieces = append(pieces, string(out[:n]))
		out = out[n:]
	}
	return pieces
}

// incompleteTail returns the length of the prefix of b that ends on a
// complete UTF-8 character and outside any escape sequence.
func incompleteTail(b []byte) int {
	end := len(b)
	if i := bytes.LastIndexByte(b, esc); i >= 0 && !sequenceComplete(b[i:]) {
		end = i
	}
	for k := 1; k <= utf8.UTFMax && k <= end; k++ {
		c := b[end-k]
		if c < utf8.RuneSelf {
			break
		}
		if utf8.RuneStart(c) {
			if !utf8.FullRune(b[end-k : end]) {
				end -= k
			}
			break
		}
	}
	return end
}

// sequenceComplete reports whether the escape sequence at the start of s is
// complete.
func sequenceComplete(s []byte) bool {
	if len(s) < 2 {
		return false
	}
	switch s[1] {
	case '[':
		for _, c := range s[2:] {
			if c >= 0x40 && c <= 0x7e {
				return true
			}
		}
		return false
	case ']', 'P', '_', '^':
		for i := 2; i < len(s); i++ {
			if s[i] == bel || s[i] == esc && i+1 < len(s) && s[i+1] == '\\' {
				return true
			}
		}
		return false
	}
	return true
}

// stripShellIntegration removes OSC 133 and OSC 633 sequences.
func stripShellIntegration(b []byte) []byte {
	out := make([]byte, 0, len(b))
	for i := 0; i < len(b); {
		if b[i] == esc && i+1 < len(b) && b[i+1] == ']' &&
			(bytes.HasPrefix(b[i+2:], []byte("133;")) || bytes.HasPrefix(b[i+2:], []byte("633;"))) {
			if end := oscEnd(b[i:]); end > 0 {
				i += end
				continue
			}
		}
		out = append(out, b[i])
		i++
	}
	return out
}

func oscEnd(s []byte) int {
	for i := 2; i < len(s); i++ {
		if s[i] == bel {
			return i + 1
		}
		if s[i] == esc && i+1 < len(s) && s[i+1] == '\\' {
			return i + 2
		}
	}
	return 0
}
