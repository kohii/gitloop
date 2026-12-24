//go:build !cgo

package treewatch

// Without cgo the build fails anyway, on an undefined Watch. This makes the
// error name the cause.
var _ = gitloop_on_macOS_needs_cgo_and_the_Xcode_Command_Line_Tools
