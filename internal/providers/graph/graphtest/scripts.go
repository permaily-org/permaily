// Package graphtest is a played Microsoft Graph mail API for the Graph
// adapter's tests (ADR 0042, pull request 5): one mailbox behind HTTPS with a
// certificate for graph.microsoft.com under a throwaway test CA, so the
// adapter runs against it through the transport it would be given, built for
// the real URLs. It grew from the spike's graphsim (spikes/providers), whose
// identity platform is left behind: tokens are pull request 3's.
//
// Outlook stays off (decision 18) and nothing here was observed on
// Microsoft's servers. Every scripted answer names the documentation page it
// follows and says whether that page documents it ("as documented") or is
// silent, in which case the answer is an assumption and the question is
// T201's, the real check before Outlook is switched on (Scripts). Each
// answer in the code names its script.
//
// Tests only (depguard no-fakes-in-production).
package graphtest

// Status says how far the documentation backs a scripted answer.
type Status string

const (
	// Documented: the answer's shape is taken from the cited page.
	Documented Status = "as documented"
	// Undocumented: the cited page is silent; the answer is an assumption
	// and the question is listed for T201.
	Undocumented Status = "not documented (T201)"
)

// Script is one scripted answer of the played server.
type Script struct {
	ID     string
	What   string
	Source string
	Status Status
}

// Documentation pages, read on 2026-11-27 (the spike) and 2026-12-24.
const (
	docMailFolder     = "https://learn.microsoft.com/en-us/graph/api/resources/mailfolder?view=graph-rest-1.0"
	docListFolders    = "https://learn.microsoft.com/en-us/graph/api/user-list-mailfolders?view=graph-rest-1.0"
	docMessageDelta   = "https://learn.microsoft.com/en-us/graph/api/message-delta?view=graph-rest-1.0"
	docDeltaMsgs      = "https://learn.microsoft.com/en-us/graph/delta-query-messages"
	docDelta          = "https://learn.microsoft.com/en-us/graph/delta-query-overview"
	docImmutable      = "https://learn.microsoft.com/en-us/graph/outlook-immutable-id"
	docErrors         = "https://learn.microsoft.com/en-us/graph/errors"
	docThrottling     = "https://learn.microsoft.com/en-us/graph/throttling"
	docFolderDelete   = "https://learn.microsoft.com/en-us/graph/api/mailfolder-delete?view=graph-rest-1.0"
	docFolderMove     = "https://learn.microsoft.com/en-us/graph/api/mailfolder-move?view=graph-rest-1.0"
	docMIME           = "https://learn.microsoft.com/en-us/graph/outlook-get-mime-message"
	docQueryParams    = "https://learn.microsoft.com/en-us/graph/query-parameters"
	docGetMessage     = "https://learn.microsoft.com/en-us/graph/api/message-get?view=graph-rest-1.0"
	docGetMailFolder  = "https://learn.microsoft.com/en-us/graph/api/mailfolder-get?view=graph-rest-1.0"
	docAuthentication = "https://learn.microsoft.com/en-us/graph/auth/auth-concepts"
)

// Scripts lists every scripted answer.
var Scripts = []Script{
	{"bearer-401", "a request without a valid access token: 401 InvalidAuthenticationToken", docAuthentication + " " + docErrors, Documented},
	{"error-shape", `{"error": {"code", "message", "innerError"}}; react to "code", never to "message"`, docErrors, Documented},
	{"well-known-names", "the well-known folder names resolve by GET /me/mailFolders/{name}, whatever the mailbox's locale", docMailFolder, Documented},
	{"well-known-missing", "a well-known name the mailbox has no folder for (scheduled, here): 404 ErrorItemNotFound", docGetMailFolder + " " + docErrors, Undocumented},
	{"recoverable-items-hidden", "recoverableitemsdeletions is hidden and outside the root's subtree: its lookup answers, no listing gives it", docMailFolder, Undocumented},
	{"localised-display-names", "the display names of a localised mailbox's well-known folders (illustrative)", docMailFolder, Undocumented},
	{"well-known-immovable", "well-known folders cannot be moved, renamed or deleted (mailFolder: move lists no exception)", docFolderMove + " " + docFolderDelete, Undocumented},
	{"folder-delete-destination", "a folder the person deletes moves under deleted items, its messages' parentFolderId unchanged", docFolderDelete, Undocumented},
	{"folder-ids-constant", "folder ids never change", docImmutable, Documented},
	{"folder-list-root", "GET /me/mailFolders lists the root's children only, search folders among them; childFolders the rest", docListFolders, Documented},
	{"folder-list-hidden", "listings hide hidden folders unless includeHiddenFolders=true", docListFolders, Documented},
	{"folder-list-paging", "a listing past its page size (10 by default, $top) answers an @odata.nextLink", docListFolders + " " + docQueryParams, Documented},
	{"folder-list-next-form", "the listing's nextLink: the request's path, its $top and includeHiddenFolders again, and $skip", docListFolders, Undocumented},
	{"search-folder-type", `a search folder is listed with "@odata.type": "#microsoft.graph.mailSearchFolder"`, docListFolders, Documented},
	{"delta-per-folder", "message delta is per folder; child folders are tracked separately", docDeltaMsgs, Documented},
	{"delta-links", "a page has @odata.nextLink ($skiptoken) or @odata.deltaLink ($deltatoken), never both", docDelta, Documented},
	{"delta-link-forms", "links in the mailfolders('{id}') form (example 1) or the mailFolders/{id} form (example 2)", docDeltaMsgs, Documented},
	{"delta-select-encoded", "a link encodes the first request's $select; it need not be sent again", docDeltaMsgs, Documented},
	{"delta-maxpagesize", "Prefer: odata.maxpagesize sets the page size", docMessageDelta + " " + docDeltaMsgs, Documented},
	{"delta-removed", `a message deleted or moved out of the folder: {"id", "@removed": {"reason": "deleted"}}`, docMessageDelta + " " + docDeltaMsgs, Documented},
	{"delta-replays", "a later round may list a change again", docDelta, Documented},
	{"next-link-reusable", "a nextLink followed again answers the same page", docDelta, Undocumented},
	{"delta-token-expired", "an expired token: 400 with code syncStateNotFound (the status is a 40X, not stated)", docDelta, Documented},
	{"delta-reset-410", "410 Gone with a Location holding an empty $deltatoken: start again", docDelta, Documented},
	{"delta-reset-code", "the 410's code is resyncRequired", docDelta, Undocumented},
	{"immutable-ids", `Prefer: IdType="ImmutableId" per request; the id survives moves between folders`, docImmutable, Documented},
	{"regular-ids-change", "without the preference a message's id changes when it moves", docImmutable, Documented},
	{"message-select", "GET /me/messages/{id}?$select=parentFolderId answers the id and the parent", docGetMessage, Documented},
	{"item-not-found", "a message deleted for good: 404 ErrorItemNotFound", docErrors, Undocumented},
	{"malformed-id", "a malformed message id: 400 ErrorInvalidIdMalformed", docErrors, Undocumented},
	{"folder-not-found", "a folder that does not exist: 404 ErrorItemNotFound", docErrors, Undocumented},
	{"mime-value", "GET /me/messages/{id}/$value answers the MIME message", docMIME, Documented},
	{"throttle-429", "429 with Retry-After in seconds and code TooManyRequests", docThrottling, Documented},
	{"retry-after-503", "503 may carry Retry-After", docErrors, Documented},
	{"graph-403-ca", "403 with a conditional-access challenge (insufficient_claims)", docErrors, Documented},
	{"hostile-duplicate", "a member that carries meaning named twice, or in another case (code, id, parentFolderId, a link): never documented, read as no fact", docErrors, Undocumented},
	{"hostile-big-failure", "a failure whose Content-Length announces past every bound: its status and Retry-After are the answer", docErrors + " " + docThrottling, Undocumented},
}
