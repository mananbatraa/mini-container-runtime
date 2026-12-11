//go:build !amd64 && !arm64

package security

// nativeArch is nil where no syscall table is compiled in; Filter then
// returns an error unless seccomp is unconfined.
var nativeArch *arch
