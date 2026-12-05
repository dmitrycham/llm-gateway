//go:build race

package pii_test

// raceEnabled reports that the tests run with -race, which makes the scan about 25 times
// slower; TestRedactLongInputs then uses smaller inputs.
const raceEnabled = true
