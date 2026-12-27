package s3

import "time"

// SetLimits makes the parts small and the wait short, for tests.
func (files *Files) SetLimits(partSize int64, stallTimeout time.Duration) {
	files.partSize = partSize
	files.stallTimeout = stallTimeout
}
