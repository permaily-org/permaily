package inbox_test

import (
	"bytes"
	"context"
	"encoding/base64"
	"io"
	"mime"
	"strings"
	"testing"

	"github.com/emersion/go-message"
	"github.com/emersion/go-message/charset"

	"github.com/permaily-org/permaily/internal/inbox"
)

// Encoded words cost about what they hold, in any charset.
func TestEncodedWordsCostWhatTheyHold(t *testing.T) {
	for name, head := range map[string]string{
		"a parameter each":        parameters("Content-Type: text/plain", `;a%x="=?koi8-r?q?a?="`, 4_000),
		"one parameter":           `Content-Type: text/plain; name="` + strings.Repeat("=?koi8-r?q?a?=", 8_000) + "\"\n",
		"a disposition":           `Content-Disposition: inline; filename="` + strings.Repeat("=?shift_jis?b?YQ==?=", 6_000) + "\"\n",
		"the subject":             "Subject: " + strings.Repeat("=?windows-1251?q?a?= ", 8_000) + "\n",
		"a charset nobody knows":  `Content-Type: text/plain; name="` + strings.Repeat("=?nothing?q?a?=", 8_000) + "\"\n",
		"a charset of its quirks": `Content-Type: text/plain; name="` + strings.Repeat("=?x-utf_8j?q?a?=", 8_000) + "\"\n",
	} {
		raw := []byte("From: a@example.org\n" + head + "\nhello")
		if n := allocated(func() { inbox.Parse(context.Background(), raw) }); n > 120<<20 {
			t.Errorf("%s: %d KiB took %d MiB", name, len(raw)>>10, n>>20)
		}
	}
}

// What an encoded word reads as is what go-message's own charsets make of it,
// whatever the charset and the bytes, its errors included.
func TestEncodedWordsReadAsTheLibraryReadsThem(t *testing.T) {
	names := strings.Fields(`utf-8 us-ascii iso-8859-1 iso-8859-2 iso-8859-5 iso-8859-7 iso-8859-8-i iso-8859-15 latin1 l2
		windows-1250 windows-1251 windows-1252 windows-1256 cp1252 cp866 ibm866 koi8-r koi8-u macintosh x-mac-cyrillic
		gb2312 gbk gb18030 hz-gb-2312 big5 shift_jis x-sjis euc-jp iso-2022-jp euc-kr ks_c_5601-1987 utf-16 utf-16le utf-16be
		utf-7 ansi_x3.110-1983 x-utf_8j replacement x-user-defined unicode-1-1-utf-8 nothing 8bit`)
	all := make([]byte, 256)
	for i := range all {
		all[i] = byte(i)
	}
	texts := [][]byte{nil, []byte("a"), []byte("plain text"), {0xcf, 0xf0, 0xe8, 0xe2}, {0x82, 0xa0}, {0x82}, []byte("\x1b$B$\"\x1b(B"), {0xfe, 0xff, 0, 'a'}, {0xff, 0xfe, 'a', 0}, {0, 'a', 0}, all}
	library := mime.WordDecoder{CharsetReader: charset.Reader}
	ours := mime.WordDecoder{CharsetReader: message.CharsetReader}
	for _, name := range names {
		for _, text := range texts {
			word := "=?" + name + "?b?" + base64.StdEncoding.EncodeToString(text) + "?="
			for _, header := range []string{word, word + " " + word, "x " + word + " y"} {
				want, werr := library.DecodeHeader(header)
				got, gerr := ours.DecodeHeader(header)
				if got != want || (gerr == nil) != (werr == nil) {
					t.Errorf("%s %x: %q %v, the library reads %q %v", name, text, got, gerr, want, werr)
				}
			}
			// A body is no encoded word: read as it comes, by the library.
			lr, lerr := charset.Reader(name, io.MultiReader(bytes.NewReader(text)))
			or, oerr := message.CharsetReader(name, io.MultiReader(bytes.NewReader(text)))
			if (lerr == nil) != (oerr == nil) {
				t.Errorf("%s: a body: %v, the library %v", name, oerr, lerr)
			} else if lerr == nil {
				want, _ := io.ReadAll(lr)
				if got, _ := io.ReadAll(or); !bytes.Equal(got, want) {
					t.Errorf("%s: a body %x reads %q, the library %q", name, text, got, want)
				}
			}
		}
	}
}
