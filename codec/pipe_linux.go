//go:build linux

package codec

import (
	"io"
	"os"

	"golang.org/x/sys/unix"
)

func tuneOutputPipe(w io.Writer) {
	if f, ok := w.(*os.File); ok {
		_, _ = unix.FcntlInt(f.Fd(), unix.F_SETPIPE_SZ, 8192)
	}
}
