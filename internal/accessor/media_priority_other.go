//go:build !linux

package accessor

// lowerProcessPriority does nothing here: the server runs on Linux in
// production, and this only spares the CPU for serving there.
func lowerProcessPriority(int) {}
