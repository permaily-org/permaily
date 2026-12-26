//go:build dev && race

package main

// raceOn: the race detector multiplies what the heap holds, so a test
// measures it and reports, and asserts no bound.
const raceOn = true
