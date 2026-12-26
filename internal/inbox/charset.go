package inbox

import (
	"bytes"
	"fmt"
	"io"

	"github.com/emersion/go-message"
	"github.com/emersion/go-message/charset"
	"golang.org/x/text/encoding"
	"golang.org/x/text/encoding/charmap"
	"golang.org/x/text/encoding/htmlindex"
	"golang.org/x/text/encoding/ianaindex"
	"golang.org/x/text/encoding/unicode"
)

// An encoded word of a header is converted here at once, in what it needs; a
// body goes through go-message's charset.Reader, which has a body's buffers.
func init() { message.CharsetReader = charsetReader }

// charsetReader is go-message's CharsetReader: what charset.Reader reads,
// from an encoded word without its buffers.
func charsetReader(name string, input io.Reader) (io.Reader, error) {
	word, ok := input.(*bytes.Reader) // as mime.WordDecoder gives one
	if !ok {
		return charset.Reader(name, input)
	}
	enc := encodingNamed(name)
	if enc == nil {
		return charset.Reader(name, input) // unknown to it too: its error
	}
	raw := make([]byte, word.Len())
	_, _ = word.Read(raw) // from memory: only io.EOF, for no bytes
	text, err := enc.NewDecoder().Bytes(raw)
	if err != nil {
		return nil, fmt.Errorf("inbox: an encoded word in %q: %w", name, err)
	}
	return bytes.NewReader(text), nil
}

// encodingNamed is the encoding charset.Reader finds for a name, in lower
// case, its two quirks included; nil when it knows none.
func encodingNamed(name string) encoding.Encoding {
	switch name {
	case "ansi_x3.110-1983":
		return charmap.ISO8859_1
	case "x-utf_8j":
		return unicode.UTF8
	}
	for _, find := range []func() (encoding.Encoding, error){
		func() (encoding.Encoding, error) { return ianaindex.MIME.Encoding(name) },
		func() (encoding.Encoding, error) { return ianaindex.MIME.Encoding("cs" + name) },
		func() (encoding.Encoding, error) { return htmlindex.Get(name) },
	} {
		if enc, err := find(); err == nil && enc != nil {
			return enc
		}
	}
	return nil
}
