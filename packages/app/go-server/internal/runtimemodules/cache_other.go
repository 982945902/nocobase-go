//go:build !unix

package runtimemodules

// Platforms without POSIX ownership checks use a fresh directory instead of
// reusing a cache left by an earlier process.
func privateCache(string) bool { return false }
