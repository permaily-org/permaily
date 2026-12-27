package graph

import (
	"bytes"
	"encoding/json"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/permaily-org/permaily/internal/providers"
)

// graphSeeds are answers Graph documents and hostile ones the review of
// #304 played: members twice or in another case, lists and strings past
// their bounds, cut answers.
var graphSeeds = []string{
	`{"value":[{"id":"AAMk1=","receivedDateTime":"2026-12-24T10:00:00Z","parentFolderId":"AQMk-inbox=="},{"id":"AAMk2=","@removed":{"reason":"deleted"}}],"@odata.deltaLink":"https://graph.microsoft.com/v1.0/me/mailFolders('AQMk-inbox==')/messages/delta?$deltatoken=x"}`,
	`{"@odata.context":"x","value":[],"@odata.nextLink":"https://graph.microsoft.com/v1.0/me/mailFolders/AQMk-inbox==/messages/delta?$skiptoken=y"}`,
	`{"value":[{"@odata.type":"#microsoft.graph.mailFolder","id":"AQMkA=","parentFolderId":"AQMkP=","childFolderCount":2}],"@odata.nextLink":"https://graph.microsoft.com/v1.0/me/mailFolders?$skip=10"}`,
	`{"id":"AAMk1=","parentFolderId":"AQMk-junkemail=="}`,
	`{"error":{"code":"ErrorItemNotFound","message":"x","innerError":{"date":"y"}}}`,
	`{"error":{"code":"ErrorAccessDenied","code":"ErrorItemNotFound"}}`,
	`{"error":{"code":"ErrorAccessDenied","Code":"ErrorItemNotFound"}}`,
	`{"error":{"\u0063ode":"ErrorItemNotFound"},"ERROR":{}}`,
	`{"id":"AAMk1=","parentFolderId":"A","parentFolderId":"B"}`,
	`{"id":"AAMk1=","ID":"AAMk2="}`,
	`{"value":[{"id":"AAMk1=","Id":"AAMk2="}],"@odata.deltaLink":"x"}`,
	`{"value":[{"id":"AAMk1=","@removed":null,"@Removed":{}}],"@odata.deltaLink":"x"}`,
	`{"value":[],"Value":[],"@odata.deltaLink":"x"}`,
	`{"value":[{"id":"AQMkA=","childFolderCount":1.5}]}`,
	`{"value":[{"id":"AQMkA=","childFolderCount":-1}]}`,
	`{"value":[` + strings.Repeat(`{},`, 120) + `{}]}`,
	`{"value":[{"id":"` + strings.Repeat("A", providers.MaxIDBytes+1) + `"}],"@odata.deltaLink":"x"}`,
	`{"value":[` + strings.Repeat("[", 64) + `]}`,
	`{"x":` + strings.Repeat(`[`, 40) + `}`,
	`{"value":[{"id":"AAMk1="`,
	`{"value":null,"@odata.deltaLink":"x"}`,
}

// FuzzGraphDecoders: no answer makes a decoder panic, take what is not
// JSON, give a member that carries meaning from an answer that names it
// twice, or return a value outside the seam's bounds.
func FuzzGraphDecoders(f *testing.F) {
	for _, s := range graphSeeds {
		f.Add(s)
	}
	f.Fuzz(func(t *testing.T, in string) {
		valid := json.Valid([]byte(in))
		d, err := decodeDelta(strings.NewReader(in), "", false)
		if err == nil {
			if !valid {
				t.Fatalf("delta took %q", in)
			}
			if len(d.changes) > providers.GraphPageSize || len(d.next) > providers.MaxLinkBytes || len(d.delta) > providers.MaxLinkBytes {
				t.Fatalf("delta out of bounds: %q", in)
			}
			for _, c := range d.changes {
				if !segment(c.Occurrence.ID, providers.MaxIDBytes) || c.Parent != "" && !segment(c.Parent, providers.MaxFolderBytes) {
					t.Fatalf("a change out of bounds: %+v", c)
				}
			}
		}
		fp, err := decodeFolders(strings.NewReader(in))
		if err == nil {
			if !valid || len(fp.folders) > folderPageMax {
				t.Fatalf("folders took %q", in)
			}
			for _, f := range fp.folders {
				if !segment(f.id, providers.MaxFolderBytes) || f.children < 0 {
					t.Fatalf("a folder out of bounds: %+v", f)
				}
			}
		}
		if _, _, err := decodeOne(strings.NewReader(in), errorBodyBytes); err == nil && !valid {
			t.Fatalf("one took %q", in)
		}
		if code := errorCode(strings.NewReader(in), errorBodyBytes); code != "" {
			if !valid || len(code) > maxCode {
				t.Fatalf("a code from %q", in)
			}
			// What encoding/json reads must agree: an answer from which it
			// would read another code (a duplicate, in any case) gives none.
			var e struct {
				Error struct {
					Code string `json:"code"`
				} `json:"error"`
			}
			if utf8.ValidString(code) && json.NewDecoder(bytes.NewReader([]byte(in))).Decode(&e) == nil && e.Error.Code != code {
				t.Fatalf("errorCode %q, encoding/json %q, of %q", code, e.Error.Code, in)
			}
		}
	})
}
