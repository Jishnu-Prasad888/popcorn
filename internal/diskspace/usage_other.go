//go:build !linux && !darwin

package diskspace

// usage is not implemented here, so no reserve is enforced.
func usage(string) (avail, total uint64, ok bool) { return 0, 0, false }
