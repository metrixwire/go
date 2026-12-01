package metrixwire

import "testing"

// Test helpers for the external test package.

func EnableForTest(t *testing.T) func() []map[string]any {
	c := enable(t)
	return func() []map[string]any {
		flushNow()
		return c.take()
	}
}
