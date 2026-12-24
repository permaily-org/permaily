package attestation

// ProvidersStatus is what an enclave publishes of reading mail from
// providers (ADR 0042, "What /status and permaily-verify show"), in
// Status.Providers. Pull request 0 of ADR 0042 defines it; pull request 9
// fills it from the image's configuration, the providers' applications and
// the provider egress policy, and adds permaily-verify's checks against its
// pinned policy and determination. Everything but Ready and each kind's
// SecretSet is compiled into the image. It never holds a count, an
// address, an account, a mailbox identifier or a provider's error text.
type ProvidersStatus struct {
	// Open is the barrier: false in every release before the opening one.
	Open bool `json:"open"`
	// OutlookOpen is Outlook's own switch: false in every release before
	// Outlook's.
	OutlookOpen bool `json:"outlook_open"`
	// Determination is the dated sections of ADR 0042 holding the owner's
	// legal determination the image compiles; empty before the opening
	// release. permaily-verify pins it.
	Determination []ProvidersDetermination `json:"determination"`
	// Uses are, per kind ("gmail", "outlook", "imap"), the uses compiled
	// from the determination.
	Uses map[string]ProvidersUses `json:"uses"`
	// Ready is Gmail's and IMAP's joint readiness now: Google's mail
	// secret installed and matching the image's client identifier, and the
	// closed IMAP list not empty. Reported, not pinned: it is run-time
	// state.
	Ready bool `json:"ready"`
	// Kinds are, per kind, whether its secret is set; IMAP has none.
	Kinds map[string]ProvidersKind `json:"kinds"`
	// Scopes are, per kind, the scopes requested and the granted
	// allowlists, exactly as compiled; none for IMAP.
	Scopes map[string]ProvidersScopes `json:"scopes"`
	// ReadOnly is true: Permaily never changes, moves or sends anything in
	// a mailbox. Push is false: polling only. Revokes is false: Permaily
	// does not call a provider's revocation at disconnect. permaily-verify
	// fails on ReadOnly false and on Push true.
	ReadOnly bool `json:"read_only"`
	Push     bool `json:"push"`
	Revokes  bool `json:"revokes"`
	// PollSeconds is ProvidersPollSeconds; permaily-verify fails under it.
	PollSeconds int `json:"poll_seconds"`
	// HistoryDays are the history choices offered.
	HistoryDays []int `json:"history_days"`
	// ClientIDs are the mail applications' client identifiers, by
	// "google" and "microsoft"; Microsoft's empty until Outlook's release.
	ClientIDs map[string]string `json:"client_ids"`
	// Egress is the complete provider egress policy, as compiled: each
	// HTTPS destination and each IMAP host. permaily-verify fails on any
	// difference from its pinned policy, and on a Microsoft destination
	// while OutlookOpen is false.
	Egress ProvidersEgress `json:"egress"`
	// TokenStorage is ProvidersTokenStorage.
	TokenStorage string `json:"token_storage"`
	// TestSubjects, on a staging image only, is how many test subjects it
	// compiles; absent in production.
	TestSubjects int `json:"test_subjects,omitempty"`
}

// The constants a ProvidersStatus says.
const (
	// ProvidersPollSeconds is how often a provider mailbox is polled.
	ProvidersPollSeconds = 300
	// ProvidersTokenStorage: refresh tokens and app passwords are sealed in
	// each mailbox's partition under its own key.
	ProvidersTokenStorage = "sealed_per_mailbox" //nolint:gosec // G101: where tokens are kept, not a token
	// ProvidersIMAPTLS is how an IMAP host is reached: TLS from the first
	// byte, on 993.
	ProvidersIMAPTLS = "implicit"
)

// ProvidersDetermination is one dated section of the owner's legal
// determination: its date (YYYY-MM-DD) and the SHA-256 of its text, hex.
type ProvidersDetermination struct {
	Date   string `json:"date"`
	SHA256 string `json:"sha256"`
}

// ProvidersUses are a kind's uses: the model, vendors, and DKIM's lookups.
type ProvidersUses struct {
	Model   bool `json:"model"`
	Vendors bool `json:"vendors"`
	DKIM    bool `json:"dkim"`
}

// ProvidersKind is what is said of one kind now.
type ProvidersKind struct {
	// SecretSet says the operator installed its mail application's secret
	// and it matches the image's client identifier; absent for IMAP.
	SecretSet *bool `json:"secret_set,omitempty"`
}

// ProvidersScopes are one kind's scopes: what is requested, what a grant
// must hold, and what it may hold besides.
type ProvidersScopes struct {
	Requested []string `json:"requested"`
	Must      []string `json:"must"`
	May       []string `json:"may"`
}

// ProvidersEgress is the provider egress policy as published.
type ProvidersEgress struct {
	Destinations []ProvidersDestination `json:"destinations"`
	IMAP         []ProvidersIMAPHost    `json:"imap"`
}

// ProvidersDestination is one HTTPS destination: its host and port, the
// HTTP version compiled for it ("h2" or "http/1.1"), and each method with
// the path templates it may ask.
type ProvidersDestination struct {
	Host   string           `json:"host"`
	Port   int              `json:"port"`
	HTTP   string           `json:"http"`
	Routes []ProvidersRoute `json:"routes"`
}

// ProvidersRoute is a method and a path template ("{id}" one percent-encoded
// segment, "{tenant}" only the record's tid).
type ProvidersRoute struct {
	Method string `json:"method"`
	Path   string `json:"path"`
}

// ProvidersIMAPHost is one host of the closed list: port 993, TLS
// ProvidersIMAPTLS.
type ProvidersIMAPHost struct {
	ID   string `json:"id"`
	Host string `json:"host"`
	Port int    `json:"port"`
	TLS  string `json:"tls"`
}
