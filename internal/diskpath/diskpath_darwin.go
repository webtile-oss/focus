//go:build darwin

package diskpath

import (
	"bytes"
	"unsafe"

	"golang.org/x/sys/unix"
)

const enabled = true

// storedPath asks the kernel for the path of p as stored on disk. It fails for a path that does not exist.
func storedPath(p string) (string, bool) {
	// O_EVTONLY opens for event notification only: no read permission is needed and the open does not keep a
	// volume from being unmounted. O_NONBLOCK keeps the open of a named pipe or a device from waiting for a peer.
	fd, err := unix.Open(p, unix.O_EVTONLY|unix.O_NONBLOCK|unix.O_CLOEXEC, 0)
	if err != nil {
		return "", false
	}
	defer func() { _ = unix.Close(fd) }()

	// F_GETPATH fills a buffer of PATH_MAX bytes. x/sys only exposes fcntl with a pointer argument for struct
	// types, so the buffer is passed through *Fstore_t; it is allocated as uint64s to stay 8-byte aligned.
	var raw [unix.PathMax / 8]uint64
	if err := unix.FcntlFstore(uintptr(fd), unix.F_GETPATH, (*unix.Fstore_t)(unsafe.Pointer(&raw[0]))); err != nil {
		return "", false
	}
	buf := unsafe.Slice((*byte)(unsafe.Pointer(&raw[0])), unix.PathMax)
	n := bytes.IndexByte(buf, 0)
	if n <= 0 {
		return "", false
	}
	return string(buf[:n]), true
}
