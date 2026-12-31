//go:build !windows

package cliclient

func windowsSecret(_, _, _ string, _ bool) string { return "" }
