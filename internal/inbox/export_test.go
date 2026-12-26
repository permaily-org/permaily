package inbox

import (
	"io"
	"strings"
	"time"

	"github.com/emersion/go-message"
	"github.com/emersion/go-message/textproto"
)

// ParserMIME walks raw as walkParts does, with go-message and without its
// limits: every boundary it split a part on, how many entities it read (the
// message included) and the largest headerSize of a part's header.
func ParserMIME(raw []byte) (boundaries []string, parts, maxHeader int) {
	h, body, err := readHeader(raw)
	if err != nil {
		return nil, 0, 0
	}
	var walk func(h message.Header, body io.Reader, depth int)
	walk = func(h message.Header, body io.Reader, depth int) {
		parts++
		if s := headerSize(h); parts > 1 && s > maxHeader {
			maxHeader = s
		}
		t, params, _ := h.ContentType()
		if !strings.HasPrefix(t, "multipart/") || depth >= MaxMIMEDepth {
			return
		}
		mr := textproto.NewMultipartReader(body, params["boundary"])
		for {
			p, err := mr.NextPart()
			if err != nil {
				return
			}
			boundaries = append(boundaries, params["boundary"])
			walk(message.Header{Header: p.Header}, p, depth+1)
		}
	}
	walk(h, body, 0)
	return boundaries, parts, maxHeader
}

// PreflightMIMESaw is PreflightMIME, with every boundary it collected.
func PreflightMIMESaw(raw []byte) (saw []string, err error) {
	_, err = preflightMIME(raw, func(b []byte) { saw = append(saw, string(b)) })
	return saw, err
}

// MatchBounds are a page of matches' bounds and clock, set low by the tests
// of Matcher (ADR 0027, Q28: MatchMaxRead 7, two raw reads). Zero fields
// keep the defaults.
type MatchBounds struct {
	Read, TextReads, Undecided int
	Soft                       time.Duration
	Now                        func() time.Time
}

// NewMatcherWith is NewMatcher with bounds of the test's.
func NewMatcherWith(st ReadStore, eval Evaluate, mb MatchBounds) Matcher {
	m := NewMatcher(st, eval).(*storeMatcher)
	if mb.Read > 0 {
		m.bounds.read = mb.Read
	}
	if mb.TextReads > 0 {
		m.bounds.textReads = mb.TextReads
	}
	if mb.Undecided > 0 {
		m.bounds.undecided = mb.Undecided
	}
	if mb.Soft > 0 {
		m.bounds.soft = mb.Soft
	}
	if mb.Now != nil {
		m.now = mb.Now
	}
	return m
}

// IDAt is the smallest message identifier of a nanosecond.
func IDAt(t time.Time) string { return idAt(t) }
