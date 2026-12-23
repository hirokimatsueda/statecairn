package auditexport

import "time"

// SetLimits replaces MaxRows and Run's delays for a test.
func SetLimits(e *Exporter, maxRows int, start, interval, catchUp time.Duration) {
	e.maxRows, e.startDelay, e.interval, e.catchUpDelay = maxRows, start, interval, catchUp
}
