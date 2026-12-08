package testproc

import (
	"testing"
	"time"
)

// CleanupWithin is Cleanup with its own grace, so a test of it need not wait out Grace.
func CleanupWithin(t testing.TB, grace time.Duration, paths ...string) { cleanup(t, grace, paths) }
