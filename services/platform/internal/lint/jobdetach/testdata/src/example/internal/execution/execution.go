package execution

import "context"

func detached(ctx context.Context) (context.Context, context.CancelFunc) {
	return context.WithCancel(context.WithoutCancel(ctx))
}

func record(ctx context.Context) {
	work := context.WithoutCancel(ctx) // want `use detached`
	_ = work
	detach := context.WithoutCancel // want `use detached`
	_ = detach
	work, cancel := detached(ctx)
	defer cancel()
	_ = work
}

type service struct{}

// A method named detached isn't the helper.
func (service) detached(ctx context.Context) context.Context {
	return context.WithoutCancel(ctx) // want `use detached`
}
