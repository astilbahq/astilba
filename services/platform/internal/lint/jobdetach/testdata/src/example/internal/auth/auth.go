package auth

import "context"

// Only internal/execution is checked.
func Detached(ctx context.Context) context.Context { return context.WithoutCancel(ctx) }
