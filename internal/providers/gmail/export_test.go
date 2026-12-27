package gmail

import "time"

// SetTimeout shortens a's call timeout, for the test of a call past it.
func SetTimeout(a *Adapter, d time.Duration) { a.timeout = d }
