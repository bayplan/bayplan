package ws

import (
	"strings"
	"unicode/utf8"
)

// textChunker turns the raw byte chunks of a log stream into valid UTF-8 for
// TEXT frames. The browser closes the socket on a text frame that is not
// valid UTF-8 (RFC 6455), and a fixed-size read can cut a multi-byte
// character in two: its incomplete tail is held back and sent with the next
// chunk. Bytes that are invalid in the source itself (a binary write to
// stdout) become U+FFFD instead of killing the stream.
type textChunker struct {
	pending []byte // incomplete trailing rune of the previous chunk (max. 3 bytes)
}

// next returns the text to send for chunk b (possibly empty).
func (c *textChunker) next(b []byte) string {
	data := b
	if len(c.pending) > 0 {
		data = append(c.pending, b...)
		c.pending = nil
	}
	cut := incompleteTail(data)
	if cut < len(data) {
		c.pending = append([]byte(nil), data[cut:]...)
	}
	return strings.ToValidUTF8(string(data[:cut]), "�")
}

// flush returns whatever is still held back, at the end of the stream.
func (c *textChunker) flush() string {
	out := strings.ToValidUTF8(string(c.pending), "�")
	c.pending = nil
	return out
}

// incompleteTail returns where a rune cut short at the end of data begins, or
// len(data) if data does not end mid-rune.
func incompleteTail(data []byte) int {
	for i := len(data) - 1; i >= 0 && i > len(data)-utf8.UTFMax; i-- {
		if utf8.RuneStart(data[i]) {
			if !utf8.FullRune(data[i:]) {
				return i
			}
			break
		}
	}
	return len(data)
}
