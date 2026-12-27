package graphtest

import (
	"net/http"
	"strconv"
)

// Hostile answers (review of #304): answers Graph is not documented to give,
// which the adapter must read as no fact rather than the wrong one. Each
// names its script.

// DuplicateCode is an error answer naming its code twice, first then last,
// with the second spelled as spelling gives it ("code", "Code"…): Go's
// decoder took the last in any case (script hostile-duplicate).
func DuplicateCode(status int, first, spelling, last string) Answer {
	return Answer{Status: status, Body: []byte(`{"error":{"code":"` + first + `","` + spelling + `":"` + last + `"}}`)}
}

// BigFailure is an answer of status with code and Retry-After whose
// Content-Length announces 40,000,000 bytes, past every route's bound: its
// status and Retry-After are the answer, whatever the body (script
// hostile-big-failure).
func BigFailure(status int, code, retryAfter string) Answer {
	return Answer{
		Status: status, RetryAfter: retryAfter, Body: []byte(`{"error":{"code":"` + code + `"}}`),
		Header: http.Header{"Content-Length": {strconv.Itoa(40000000)}},
	}
}
