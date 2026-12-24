//go:build race

package msgauth

// raceEnabled says the tests run under the race detector, where the cases
// that sign and verify megabytes of blank runs take minutes; the coverage
// job runs them without it.
const raceEnabled = true
