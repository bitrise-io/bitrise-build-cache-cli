// Package ctxio stops a read that outlives its context.
package ctxio

import (
	"context"
	"fmt"
	"io"
)

// Reader reads from r until ctx ends; a read after that returns ctx's error.
func Reader(ctx context.Context, r io.Reader) io.Reader {
	return readerFunc(func(p []byte) (int, error) {
		if err := ctx.Err(); err != nil {
			return 0, fmt.Errorf("read: %w", err)
		}

		return r.Read(p) //nolint:wrapcheck // io.Reader passes its error through
	})
}

type readerFunc func(p []byte) (int, error)

func (f readerFunc) Read(p []byte) (int, error) { return f(p) }
