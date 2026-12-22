//go:build !linux

package codec

import "io"

func tuneOutputPipe(io.Writer) {}
