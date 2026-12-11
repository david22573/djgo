package main

import "context"

type mpvView interface {
	PropInt(ctx context.Context, name string) (int, error)
	PropString(ctx context.Context, name string) (string, error)
	PropFloat(ctx context.Context, name string) (float64, error)
	PropBool(ctx context.Context, name string) (bool, error)
}

var _ mpvView = (*ipcClient)(nil)
