package ws

import (
	"strings"
	"testing"
	"unicode/utf8"
)

func TestTextChunker(t *testing.T) {
	euro := []byte("€") // 3 bytes
	cases := []struct {
		name   string
		chunks [][]byte
		want   string
	}{
		{"ascii", [][]byte{[]byte("ab"), []byte("c")}, "abc"},
		{"rune split 1+2", [][]byte{append([]byte("a"), euro[:1]...), append(euro[1:], 'b')}, "a€b"},
		{"rune split 2+1", [][]byte{euro[:2], euro[2:]}, "€"},
		{"rune split over three chunks", [][]byte{euro[:1], euro[1:2], euro[2:]}, "€"},
		{"invalid byte in the source", [][]byte{{'a', 0xff, 'b'}}, "a�b"},
		{"truncated rune at the end of the stream", [][]byte{append([]byte("x"), euro[:2]...)}, "x�"},
		{"emoji split", [][]byte{[]byte("🙂")[:3], []byte("🙂")[3:]}, "🙂"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			var tc textChunker
			var sb strings.Builder
			for _, ch := range c.chunks {
				out := tc.next(ch)
				if !utf8.ValidString(out) {
					t.Fatalf("frame %q is not valid UTF-8", out)
				}
				sb.WriteString(out)
			}
			sb.WriteString(tc.flush())
			if sb.String() != c.want {
				t.Fatalf("got %q, want %q", sb.String(), c.want)
			}
		})
	}
}
