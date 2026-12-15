// Copyright 2026 The Libc Authors. All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

//go:build (wasip1 || wasip2) && wasm

package libc // import "modernc.org/libc"

func init() { syscallErrnoTranslate = translateWasip1Errno }

// translateWasip1Errno maps a Go wasip1 syscall.Errno value (WASI errno
// numbering, GOROOT/src/syscall/tables_wasip1.go) to the darwin errno value
// used by the grafted darwin/arm64 constant files and the darwin-generated
// sqlite code. Names without a darwin equivalent map to ENOSYS.
func translateWasip1Errno(v int32) int32 {
	switch v {
	case 1: // E2BIG
		return 7
	case 2: // EACCES
		return 13
	case 3: // EADDRINUSE
		return 48
	case 4: // EADDRNOTAVAIL
		return 49
	case 5: // EAFNOSUPPORT
		return 47
	case 6: // EAGAIN
		return 35
	case 7: // EALREADY
		return 37
	case 8: // EBADF
		return 9
	case 9: // EBADMSG
		return 94
	case 10: // EBUSY
		return 16
	case 11: // ECANCELED
		return 89
	case 12: // ECHILD
		return 10
	case 13: // ECONNABORTED
		return 53
	case 14: // ECONNREFUSED
		return 61
	case 15: // ECONNRESET
		return 54
	case 16: // EDEADLK
		return 11
	case 17: // EDESTADDRREQ
		return 39
	case 18: // EDOM
		return 33
	case 19: // EDQUOT
		return 69
	case 20: // EEXIST
		return 17
	case 21: // EFAULT
		return 14
	case 22: // EFBIG
		return 27
	case 23: // EHOSTUNREACH
		return 65
	case 24: // EIDRM
		return 90
	case 25: // EILSEQ
		return 92
	case 26: // EINPROGRESS
		return 36
	case 27: // EINTR
		return 4
	case 28: // EINVAL
		return 22
	case 29: // EIO
		return 5
	case 30: // EISCONN
		return 56
	case 31: // EISDIR
		return 21
	case 32: // ELOOP
		return 62
	case 33: // EMFILE
		return 24
	case 34: // EMLINK
		return 31
	case 35: // EMSGSIZE
		return 40
	case 36: // EMULTIHOP
		return 95
	case 37: // ENAMETOOLONG
		return 63
	case 38: // ENETDOWN
		return 50
	case 39: // ENETRESET
		return 52
	case 40: // ENETUNREACH
		return 51
	case 41: // ENFILE
		return 23
	case 42: // ENOBUFS
		return 55
	case 43: // ENODEV
		return 19
	case 44: // ENOENT
		return 2
	case 45: // ENOEXEC
		return 8
	case 46: // ENOLCK
		return 77
	case 47: // ENOLINK
		return 97
	case 48: // ENOMEM
		return 12
	case 49: // ENOMSG
		return 91
	case 50: // ENOPROTOOPT
		return 42
	case 51: // ENOSPC
		return 28
	case 52: // ENOSYS
		return 78
	case 53: // ENOTCONN
		return 57
	case 54: // ENOTDIR
		return 20
	case 55: // ENOTEMPTY
		return 66
	case 56: // ENOTRECOVERABLE
		return 104
	case 57: // ENOTSOCK
		return 38
	case 58: // ENOTSUP
		return 45
	case 59: // ENOTTY
		return 25
	case 60: // ENXIO
		return 6
	case 61: // EOVERFLOW
		return 84
	case 62: // EOWNERDEAD
		return 105
	case 63: // EPERM
		return 1
	case 64: // EPIPE
		return 32
	case 65: // EPROTO
		return 100
	case 66: // EPROTONOSUPPORT
		return 43
	case 67: // EPROTOTYPE
		return 41
	case 68: // ERANGE
		return 34
	case 69: // EROFS
		return 30
	case 70: // ESPIPE
		return 29
	case 71: // ESRCH
		return 3
	case 72: // ESTALE
		return 70
	case 73: // ETIMEDOUT
		return 60
	case 74: // ETXTBSY
		return 26
	case 75: // EXDEV
		return 18
	case 76: // ENOTCAPABLE (no darwin equivalent)
		return 78
	case 77: // EBADFD (no darwin equivalent)
		return 78
	default:
		return 78
	}
}
