//go:build windows

package image

import (
	"context"

	"github.com/coldthunder11/lockaway/pkg/types"
)

// Provider adapts Store to runtime.ImageProvider with an optional progress hook.
type Provider struct {
	Store    *Store
	Progress ProgressFunc
}

func (p *Provider) Ensure(ctx context.Context, reference string) (*types.ImageInfo, error) {
	return p.Store.Ensure(ctx, reference, p.Progress)
}

func (p *Provider) Pull(ctx context.Context, reference string, force bool) (*types.ImageInfo, error) {
	return p.Store.Pull(ctx, reference, force, p.Progress)
}

func (p *Provider) List() ([]types.ImageInfo, error) {
	return p.Store.List()
}

func (p *Provider) Get(reference string) (*types.ImageInfo, error) {
	return p.Store.Get(reference)
}
