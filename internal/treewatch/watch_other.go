//go:build !darwin

package treewatch

import "context"

// Watch reports changes below root. See the package documentation for its
// contract.
func Watch(ctx context.Context, root string, h Handler) error {
	return watchFSNotify(ctx, root, h)
}
