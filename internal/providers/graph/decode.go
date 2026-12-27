package graph

import (
	"errors"
	"io"
	"strconv"

	"github.com/permaily-org/permaily/internal/contracts"
	"github.com/permaily-org/permaily/internal/providers"
	"github.com/permaily-org/permaily/internal/providers/jsonscan"
)

// Graph's answers are decoded as they stream (jsonscan), never read whole
// and handed to encoding/json (review of #304, finding 3): every list is
// capped before its next element is decoded, every string before more of
// it is read, what is skipped is dropped without allocating, and what a
// page keeps is charged against a decoded budget, as Gmail's codec does
// (ADR 0042, "Memory": a page's 4 MiB decoded). A member that carries
// meaning, named twice or in another case, refuses the answer before any
// fact is derived from it (finding 4).

// The codec's own failures: a page past its wire bound or its decoded
// budget, a small answer (one message, one folder, an error) past its
// bound, a list past its count, and a continuation past MaxLinkBytes.
var (
	errPage  = errors.New("graph: a page past its bound")
	errSmall = errors.New("graph: an answer past its bound")
	errItems = errors.New("graph: a list past its bound")
	errLink  = errors.New("graph: a continuation past its bound")
)

// The bytes a kept value is charged at, beside its strings: a change, a
// listed folder.
const (
	changeBytes = 256
	folderBytes = 192
)

// maxDateBytes bounds receivedDateTime; maxTypeBytes @odata.type; maxCode
// an error's code.
const (
	maxDateBytes = 64
	maxTypeBytes = 128
	maxCode      = 128
)

// The members each answer's reader acts on.
var (
	deltaNames  = []string{"value", "@odata.nextLink", "@odata.deltaLink"}
	itemNames   = []string{"id", "receivedDateTime", "parentFolderId", "@removed"}
	folderNames = []string{"value", "@odata.nextLink"}
	listedNames = []string{"@odata.type", "id", "parentFolderId", "childFolderCount"}
	oneNames    = []string{"id", "parentFolderId"}
)

// scanner reads at most bound bytes of r, answering over past them; the
// transport's own bound at the same byte (a Failure of OutcomeBounds) is
// past it too, and any other read failure is the read's.
func scanner(r io.Reader, bound int64, over error) *jsonscan.Scanner {
	return jsonscan.New(r, bound, over, overBound)
}

// budget is what a decoded page may still hold.
type budget int

func (b *budget) charge(n int) error {
	*b -= budget(n)
	if *b < 0 {
		return errPage
	}
	return nil
}

// codec is a decoder's error as the codec says it, the read under it
// considered: over when the answer passed its bound, at the codec or at the
// transport; the transport's failure as it was when a read failed (a cut
// read reads as a truncated value); the codec's error otherwise.
func codec(err error, s *jsonscan.Scanner, over error) error {
	switch {
	case errors.Is(err, over), overBound(err), overBound(s.ReadErr()):
		return over
	case s.ReadErr() != nil:
		return s.ReadErr()
	}
	return err
}

// strBound reads a string of at most limit bytes, past which it answers
// past; null and absence read as "".
func strBound(s *jsonscan.Scanner, limit int, past error) (string, error) {
	v, _, err := s.Str(limit)
	if errors.Is(err, jsonscan.ErrBound) {
		return "", past
	}
	return v, err
}

// deltaAnswer is a delta page as read.
type deltaAnswer struct {
	changes     []providers.Change
	next, delta string
	gotNext     bool
	gotDelta    bool
	gotValue    bool
}

// decodeDelta reads one delta page as it streams: value, at most
// GraphPageSize items of id, receivedDateTime, parentFolderId and
// @removed, and either @odata.nextLink or @odata.deltaLink. errItems past
// the page size, ErrBound for an id or a parent past its bound, errLink for
// a continuation past MaxLinkBytes, errPage past the wire bound or the
// decoded budget, ErrShape for any other shape.
func decodeDelta(r io.Reader, from string, live bool) (deltaAnswer, error) {
	s := scanner(r, providers.MaxPageBytes, errPage)
	left := budget(providers.MaxPageBytes)
	var a deltaAnswer
	err := s.Object(jsonscan.Names(deltaNames...), func(known string) error {
		switch known {
		case "value":
			if null, err := s.Null(); err != nil || null {
				return err
			}
			a.gotValue = true
			a.changes = []providers.Change{}
			return s.Array(func() error {
				if len(a.changes) == providers.GraphPageSize {
					return errItems
				}
				c, err := decodeItem(s, from, live)
				if err != nil {
					return err
				}
				if err := left.charge(changeBytes + len(c.Occurrence.ID) + len(c.Parent)); err != nil {
					return err
				}
				a.changes = append(a.changes, c)
				return nil
			})
		case "@odata.nextLink", "@odata.deltaLink":
			v, ok, err := s.Str(providers.MaxLinkBytes)
			if errors.Is(err, jsonscan.ErrBound) {
				return errLink
			}
			if err != nil || !ok {
				return err
			}
			if err := left.charge(len(v)); err != nil {
				return err
			}
			if known == "@odata.nextLink" {
				a.next, a.gotNext = v, true
			} else {
				a.delta, a.gotDelta = v, true
			}
			return nil
		}
		return s.Skip()
	})
	if err == nil {
		err = s.End()
	}
	if err != nil {
		return deltaAnswer{}, codec(err, s, errPage)
	}
	return a, nil
}

// decodeItem reads one delta item: an id and a parent within their bounds
// (ErrBound otherwise), its date ("" or a time; unknown when it is not
// one), and whether it is a removal (@removed of any value but null).
func decodeItem(s *jsonscan.Scanner, from string, live bool) (providers.Change, error) {
	var id, parent, date string
	removed := false
	err := s.Object(jsonscan.Names(itemNames...), func(known string) error {
		var err error
		switch known {
		case "id":
			id, err = strBound(s, providers.MaxIDBytes, jsonscan.ErrBound)
		case "parentFolderId":
			parent, err = strBound(s, providers.MaxFolderBytes, jsonscan.ErrBound)
		case "receivedDateTime":
			date, err = strBound(s, maxDateBytes, jsonscan.ErrBound)
		case "@removed":
			var null bool
			if null, err = s.Null(); err == nil && !null {
				removed = true
				err = s.Skip()
			}
		default:
			err = s.Skip()
		}
		return err
	})
	if err != nil {
		return providers.Change{}, err
	}
	if !segment(id, providers.MaxIDBytes) || (parent != "" && !segment(parent, providers.MaxFolderBytes)) {
		return providers.Change{}, jsonscan.ErrBound
	}
	c := providers.Change{Occurrence: providers.Occurrence{Kind: contracts.MailboxOutlook, ID: id}, Size: providers.UnknownSize}
	switch {
	case removed:
		c.Kind = providers.ChangeRemoved
	case live && from != "":
		c.Kind, c.Parent, c.Date = providers.ChangeChanged, parent, received(date)
	default:
		c.Kind, c.Parent, c.Date = providers.ChangeAdded, parent, received(date)
	}
	return c, nil
}

// folderAnswer is a folder listing's page as read: its folders that passed
// their checks, whether every one did (whole), and its nextLink.
type folderAnswer struct {
	folders []listedFolder
	whole   bool
	next    string
	gotNext bool
}

// listedFolder is one folder of a listing's page.
type listedFolder struct {
	typ, id, parent string
	children        int
}

// decodeFolders reads one listing's page as it streams: value, at most
// folderPageMax folders of @odata.type, id, parentFolderId and
// childFolderCount, and @odata.nextLink. A folder whose id or parent is not
// a segment, or whose childFolderCount is null or negative, is left out and
// the page is not whole; any other shape, or a value past its bound,
// refuses the page.
func decodeFolders(r io.Reader) (folderAnswer, error) {
	s := scanner(r, providers.MaxPageBytes, errPage)
	left := budget(providers.MaxPageBytes)
	a := folderAnswer{whole: true}
	gotValue := false
	err := s.Object(jsonscan.Names(folderNames...), func(known string) error {
		switch known {
		case "value":
			if null, err := s.Null(); err != nil || null {
				return err
			}
			gotValue = true
			n := 0
			return s.Array(func() error {
				if n == folderPageMax {
					return errItems
				}
				n++
				f, ok, err := decodeListed(s)
				if err != nil {
					return err
				}
				if !ok {
					a.whole = false
					return nil
				}
				if err := left.charge(folderBytes + len(f.typ) + len(f.id) + len(f.parent)); err != nil {
					return err
				}
				a.folders = append(a.folders, f)
				return nil
			})
		case "@odata.nextLink":
			v, ok, err := s.Str(providers.MaxLinkBytes)
			if errors.Is(err, jsonscan.ErrBound) {
				return errLink
			}
			a.next, a.gotNext = v, ok
			return err
		}
		return s.Skip()
	})
	if err == nil {
		err = s.End()
	}
	if err != nil {
		return folderAnswer{}, codec(err, s, errPage)
	}
	if !gotValue {
		return folderAnswer{}, jsonscan.ErrShape
	}
	return a, nil
}

// folderPageMax is the most folders one listing's page may give: the $top
// the request sends.
const folderPageMax = 100

// decodeListed reads one listed folder; ok false when it fails its checks.
func decodeListed(s *jsonscan.Scanner) (listedFolder, bool, error) {
	var f listedFolder
	gotChildren := false
	err := s.Object(jsonscan.Names(listedNames...), func(known string) error {
		var err error
		switch known {
		case "@odata.type":
			f.typ, err = strBound(s, maxTypeBytes, jsonscan.ErrBound)
		case "id":
			f.id, err = strBound(s, providers.MaxFolderBytes, jsonscan.ErrBound)
		case "parentFolderId":
			f.parent, err = strBound(s, providers.MaxFolderBytes, jsonscan.ErrBound)
		case "childFolderCount":
			var v string
			var ok bool
			if v, ok, err = s.Number(); err == nil && ok {
				n, perr := strconv.ParseInt(v, 10, 32)
				if perr != nil {
					return jsonscan.ErrShape
				}
				f.children, gotChildren = int(n), true
			}
		default:
			err = s.Skip()
		}
		return err
	})
	if err != nil {
		return listedFolder{}, false, err
	}
	ok := segment(f.id, providers.MaxFolderBytes) && (f.parent == "" || segment(f.parent, providers.MaxFolderBytes)) && gotChildren && f.children >= 0
	return f, ok, nil
}

// decodeOne reads one message's or one folder's answer within limit: its id
// and parentFolderId, each within its bound (ErrBound otherwise); errSmall
// past limit.
func decodeOne(r io.Reader, limit int64) (id, parent string, err error) {
	s := scanner(r, limit, errSmall)
	err = s.Object(jsonscan.Names(oneNames...), func(known string) error {
		var err error
		switch known {
		case "id":
			id, err = strBound(s, providers.MaxIDBytes, jsonscan.ErrBound)
		case "parentFolderId":
			parent, err = strBound(s, providers.MaxFolderBytes, jsonscan.ErrBound)
		default:
			err = s.Skip()
		}
		return err
	})
	if err == nil {
		err = s.End()
	}
	if err != nil {
		return "", "", codec(err, s, errSmall)
	}
	return id, parent, nil
}

// errorCode is Graph's error code from its documented error body
// ({"error": {"code", "message", "innerError"}}), read within limit, or ""
// when the body is not that shape whole: cut, past its bound, a code past
// maxCode, or error or code named twice or in another case. The message is
// never read.
func errorCode(r io.Reader, limit int64) string {
	s := scanner(r, limit, errSmall)
	code := ""
	err := s.Object(jsonscan.Names("error"), func(known string) error {
		if known == "" {
			return s.Skip()
		}
		return s.Object(jsonscan.Names("code"), func(known string) error {
			if known == "" {
				return s.Skip()
			}
			var err error
			code, err = strBound(s, maxCode, jsonscan.ErrBound)
			return err
		})
	})
	if err == nil {
		err = s.End()
	}
	if err != nil || s.ReadErr() != nil {
		return ""
	}
	return code
}
