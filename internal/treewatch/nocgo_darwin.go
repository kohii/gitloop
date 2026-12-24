//go:build !cgo

package treewatch

// The macOS watch needs cgo. Failing the build with a readable name beats
// installing a daemon that cannot watch anything.
var _ = gitloop_on_macOS_needs_cgo_and_the_Xcode_Command_Line_Tools
