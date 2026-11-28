//go:build !windows

package credentials

// NewSystem on non-Windows is an in-memory store: development only.
func NewSystem() Store { return NewMemory() }
