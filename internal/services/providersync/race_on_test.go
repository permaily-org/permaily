//go:build race

package providersync_test

// raceOn: the race detector makes every test several times slower, so the
// sweeps take a sparser stride under it (the full sweeps run without it).
const raceOn = true
