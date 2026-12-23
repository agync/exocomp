//go:build !linux

package executor

// killGroupOnExit is a no-op off Linux; WNOWAIT waitid pinning against PGID
// reuse is Linux-specific here, and the enforcing sandbox tier is Linux-only.
func killGroupOnExit(_ int) {}
