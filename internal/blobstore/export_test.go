package blobstore

import "time"

// SetStallTimeoutForTest overrides the per-transfer idle stall timeout in unit tests.
func (s *S3Store) SetStallTimeoutForTest(d time.Duration) {
	s.stallTimeout = d
}
