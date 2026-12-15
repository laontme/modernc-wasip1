// Copyright 2026 The Libc Authors. All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

// wasip1/wasm glue: darwin/arm64 C model (LP64) over Go's wasip1 syscall
// package (imported as unix below). Differences from darwin are handled at
// this boundary: open flags are translated in Xopen, and syscall.Errno
// values (WASI numbering) are translated to darwin errno numbering by
// translateWasip1Errno (see libc_wasip1_errno.go). Unsupported operations
// (mmap, flock, sockets, dlopen, ...) stub to ENOSYS/ENODEV; see bodies.

//go:build (wasip1 || wasip2) && wasm

package libc // import "modernc.org/libc"

import (
	crand "crypto/rand"
	"encoding/binary"
	"encoding/hex"
	"fmt"
	"io"
	"modernc.org/libc/errno"
	"modernc.org/libc/fcntl"
	"modernc.org/libc/signal"
	"modernc.org/libc/stdio"
	"modernc.org/libc/sys/stat"
	"modernc.org/libc/sys/types"
	ctime "modernc.org/libc/time"
	"modernc.org/libc/unistd"
	"os"
	"runtime"
	"strings"
	"sync"
	unix "syscall"
	"time"
	gotime "time"
	"unsafe"
)

var (
	openFlagsMu sync.Mutex
	openFlags   = map[int32]int32{}
	openPaths   = map[int32]string{}
)

// Fake MAP_SHARED mappings for SQLite WAL -shm regions; see Xmmap.
type shmMapKey struct {
	dev, ino    uint64
	off, length int64
}

type shmMapping struct {
	key  shmMapKey
	base uintptr
	buf  []byte
	fd   int32 // own fd on the -shm file, used for pread/pwrite
	refs int
}

var (
	shmMu     sync.Mutex
	shmMaps   = map[shmMapKey]*shmMapping{}
	shmByAddr = map[uintptr]*shmMapping{}
)

const (
	fileBufSize   = 4096
	fileUngetSize = 8 // Space reserved in front of the buffer for ungetc.
	fileNoBuf     = 4 // F_flags bit set by setvbuf(_IONBF).
)

var localtime ctime.Tm

var fsyncStatbuf stat.Stat

func (f file) close(t *TLS) int32 {
	r := Xclose(t, f.fd())
	Xfree(t, f.s().F_bf.F_base)
	Xfree(t, uintptr(f))
	if r < 0 {
		return stdio.EOF
	}
	return 0
}

// fillStat64 converts a Go wasip1 Stat_t into the darwin struct stat layout
// the grafted constant files and darwin-generated sqlite code expect.
// Times in ks are nanoseconds since the epoch. Blocks are 512-byte units.
func fillStat64(dst uintptr, ks *unix.Stat_t) {
	st := (*stat.Stat)(unsafe.Pointer(dst))
	*st = stat.Stat{}
	st.Fst_dev = stat.Dev_t(int32(ks.Dev))
	st.Fst_mode = stat.Mode_t(ks.Mode)
	st.Fst_nlink = stat.Nlink_t(ks.Nlink)
	st.Fst_ino = stat.X__darwin_ino64_t(ks.Ino)
	st.Fst_uid = stat.Uid_t(ks.Uid)
	st.Fst_gid = stat.Gid_t(ks.Gid)
	st.Fst_atimespec.Ftv_sec = stat.X__darwin_time_t(ks.Atime / 1e9)
	st.Fst_atimespec.Ftv_nsec = int64(ks.Atime % 1e9)
	st.Fst_mtimespec.Ftv_sec = stat.X__darwin_time_t(ks.Mtime / 1e9)
	st.Fst_mtimespec.Ftv_nsec = int64(ks.Mtime % 1e9)
	st.Fst_ctimespec.Ftv_sec = stat.X__darwin_time_t(ks.Ctime / 1e9)
	st.Fst_ctimespec.Ftv_nsec = int64(ks.Ctime % 1e9)
	st.Fst_size = stat.Off_t(ks.Size)
	st.Fst_blocks = stat.Blkcnt_t((ks.Size + 511) / 512)
	st.Fst_blksize = stat.Blksize_t(4096)
}

type Tsize_t = types.Size_t

type (
	syscallErrno = unix.Errno
	long         = types.User_long_t
	ulong        = types.User_ulong_t
)

type file uintptr

func (f file) fd() int32 { return int32((*stdio.FILE)(unsafe.Pointer(f)).F_file) }

func (f file) setFd(fd int32) { (*stdio.FILE)(unsafe.Pointer(f)).F_file = int16(fd) }

func (f file) err() bool {
	return (*stdio.FILE)(unsafe.Pointer(f)).F_flags&1 != 0
}

func (f file) setErr() {
	(*stdio.FILE)(unsafe.Pointer(f)).F_flags |= 1
}

func (f file) eof() bool {
	return (*stdio.FILE)(unsafe.Pointer(f)).F_flags&2 != 0
}

func (f file) setEOF() {
	(*stdio.FILE)(unsafe.Pointer(f)).F_flags |= 2
}

func (f file) s() *stdio.FILE { return (*stdio.FILE)(unsafe.Pointer(f)) }

// mu is the per-FILE lock, allocated behind the FILE by newFile. Every stdio function
// on a FILE holds it, so concurrent callers behave as if they used flockfile.

func (f file) mu() *sync.Mutex {
	return (*sync.Mutex)(unsafe.Pointer(uintptr(f) + unsafe.Sizeof(stdio.FILE{})))
}

// sysread reads into b and sets the EOF or error indicator. EOF is sticky until cleared.

func (f file) sysread(t *TLS, b []byte) int {
	if f.eof() {
		return 0
	}

	n, err := unix.Read(int(f.fd()), b)
	switch {
	case err != nil:
		f.setErr()
		t.setErrno(err)
		return 0
	case n == 0:
		f.setEOF()
	}
	return n
}

// fill refills the read buffer, allocating it on first use.

func (f file) fill(t *TLS) bool {
	s := f.s()
	if s.F_bf.F_base == 0 && !f.allocBuf(t) {
		return false
	}

	n := fileBufSize
	if s.F_flags&fileNoBuf != 0 {
		n = 1
	}
	s.F_p = s.F_bf.F_base + fileUngetSize
	s.F_r = int32(f.sysread(t, unsafe.Slice((*byte)(unsafe.Pointer(s.F_p)), n)))
	return s.F_r != 0
}

func (f file) allocBuf(t *TLS) bool {
	s := f.s()
	if s.F_bf.F_base = Xmalloc(t, fileUngetSize+fileBufSize); s.F_bf.F_base == 0 {
		f.setErr()
		return false
	}

	s.F_bf.F_size = fileUngetSize + fileBufSize
	s.F_p = s.F_bf.F_base + fileUngetSize
	s.F_r = 0
	return true
}

// buffered returns the unread input bytes.

func (f file) buffered() []byte {
	s := f.s()
	if s.F_r <= 0 {
		return nil
	}

	return unsafe.Slice((*byte)(unsafe.Pointer(s.F_p)), s.F_r)
}

func (f file) consume(n int) {
	s := f.s()
	s.F_p += uintptr(n)
	s.F_r -= int32(n)
}

// read reads up to len(b) bytes, bypassing the buffer for large reads.

func (f file) read(t *TLS, b []byte) int {
	n := 0
	for n < len(b) {
		if r := f.buffered(); len(r) != 0 {
			m := copy(b[n:], r)
			f.consume(m)
			n += m
			continue
		}

		if len(b)-n < fileBufSize && f.s().F_flags&fileNoBuf == 0 {
			if !f.fill(t) {
				break
			}

			continue
		}

		m := f.sysread(t, b[n:])
		if m == 0 {
			break
		}

		n += m
	}
	return n
}

// unread drops buffered input and moves the descriptor back to the stream position.
// It fails, keeping the buffer, if the descriptor is not seekable.

func (f file) unread() bool {
	s := f.s()
	if s.F_r > 0 {
		if _, err := unix.Seek(int(f.fd()), -int64(s.F_r), io.SeekCurrent); err != nil {
			return false
		}
	}

	s.F_r = 0
	return true
}

func newFile(t *TLS, fd int32) uintptr {
	p := Xcalloc(t, 1, types.Size_t(unsafe.Sizeof(stdio.FILE{})+unsafe.Sizeof(sync.Mutex{})))
	if p == 0 {
		return 0
	}

	file(p).setFd(fd)
	return p
}

func fwrite(fd int32, b []byte) (int, error) {
	if fd == unistd.STDOUT_FILENO {
		return write(b)
	}

	if dmesgs {
		dmesg("%v: fd %v: %s", origin(1), fd, hex.Dump(b))
	}
	return unix.Write(int(fd), b)
}

func X__inline_isnand(t *TLS, x float64) int32 {
	if __ccgo_strace {
		trc("t=%v x=%v, (%v:)", t, x, origin(2))
	}
	return Xisnan(t, x)
}

func X__inline_isnanf(t *TLS, x float32) int32 {
	if __ccgo_strace {
		trc("t=%v x=%v, (%v:)", t, x, origin(2))
	}
	return Xisnanf(t, x)
}

func Xfprintf(t *TLS, stream, format, args uintptr) int32 {
	if __ccgo_strace {
		trc("t=%v args=%v, (%v:)", t, args, origin(2))
	}
	b := printf(format, args)
	file(stream).mu().Lock()
	defer file(stream).mu().Unlock()

	file(stream).unread()
	n, _ := fwrite(file(stream).fd(), b)
	return int32(n)
}

// int usleep(useconds_t usec);

func Xfutimes(t *TLS, fd int32, tv uintptr) int32 {
	// wasip1 cannot set times by fd (no futimes in Go syscall).
	t.setErrno(errno.ENOSYS)
	return -1
}

// void srandomdev(void);

func Xsrandomdev(t *TLS) {
	if __ccgo_strace {
		trc("t=%v, (%v:)", t, origin(2))
	}
	var seed int64
	if err := binary.Read(crand.Reader, binary.LittleEndian, &seed); err != nil {
		panic(fmt.Sprintf("srandomdev: failed to read from crypto/rand: %v", err))
	}
	randomMu.Lock()
	randomGen.Seed(seed)
	randomMu.Unlock()
}

// int gethostuuid(uuid_t id, const struct timespec *wait);

func Xflock(t *TLS, fd, operation int32) int32 {
	// wasip1 is single-process: locking is a no-op success.
	return 0
}

// int fsctl(const char *,unsigned long,void*,unsigned int);

func Xfsctl(t *TLS, path uintptr, request ulong, data uintptr, options uint32) int32 {
	t.setErrno(errno.ENOSYS)
	return -1

}

// int * __error(void);

func X__error(t *TLS) uintptr {
	if __ccgo_strace {
		trc("t=%v, (%v:)", t, origin(2))
	}
	return t.errnop
}

// int isspace(int c);

func Xfgetc(t *TLS, stream uintptr) int32 {
	if __ccgo_strace {
		trc("t=%v stream=%v, (%v:)", t, stream, origin(2))
	}
	f := file(stream)
	s := f.s()
	mu := f.mu()
	mu.Lock()
	if s.F_r <= 0 && !f.fill(t) {
		mu.Unlock()
		return stdio.EOF
	}

	s.F_r--
	c := *(*byte)(unsafe.Pointer(s.F_p))
	s.F_p++
	mu.Unlock()
	return int32(c)
}

// char *fgets(char *s, int size, FILE *stream);

func Xlstat(t *TLS, pathname, statbuf uintptr) int32 {
	if __ccgo_strace {
		trc("t=%v statbuf=%v, (%v:)", t, statbuf, origin(2))
	}
	return Xlstat64(t, pathname, statbuf)
}

// int stat(const char *pathname, struct stat *statbuf);

func Xstat(t *TLS, pathname, statbuf uintptr) int32 {
	if __ccgo_strace {
		trc("t=%v statbuf=%v, (%v:)", t, statbuf, origin(2))
	}
	return Xstat64(t, pathname, statbuf)
}

// int chdir(const char *path);

func Xlocaltime(_ *TLS, timep uintptr) uintptr {
	loc := getLocalLocation()
	ut := *(*ctime.Time_t)(unsafe.Pointer(timep))
	t := gotime.Unix(int64(ut), 0).In(loc)
	localtime.Ftm_sec = int32(t.Second())
	localtime.Ftm_min = int32(t.Minute())
	localtime.Ftm_hour = int32(t.Hour())
	localtime.Ftm_mday = int32(t.Day())
	localtime.Ftm_mon = int32(t.Month() - 1)
	localtime.Ftm_year = int32(t.Year() - 1900)
	localtime.Ftm_wday = int32(t.Weekday())
	localtime.Ftm_yday = int32(t.YearDay() - 1)
	localtime.Ftm_isdst = Bool32(isTimeDST(t))
	_, off := t.Zone()
	localtime.Ftm_gmtoff = int64(off)
	localtime.Ftm_zone = 0
	return uintptr(unsafe.Pointer(&localtime))
}

// struct tm *localtime_r(const time_t *timep, struct tm *result);

func Xopen(t *TLS, pathname uintptr, flags int32, args uintptr) int32 {
	if __ccgo_strace {
		trc("t=%v pathname=%v flags=%v args=%v, (%v:)", t, pathname, flags, args, origin(2))
	}
	var mode types.Mode_t
	if args != 0 {
		mode = (types.Mode_t)(VaUint32(&args))
	}
	// Translate darwin open flags to Go wasip1 syscall flags. O_NONBLOCK and
	// O_CLOEXEC have no wasip1 equivalent and are dropped.
	wf := int(flags & fcntl.O_ACCMODE)
	if flags&fcntl.O_CREAT != 0 {
		wf |= unix.O_CREAT
	}
	if flags&fcntl.O_EXCL != 0 {
		wf |= unix.O_EXCL
	}
	if flags&fcntl.O_TRUNC != 0 {
		wf |= unix.O_TRUNC
	}
	if flags&fcntl.O_APPEND != 0 {
		wf |= unix.O_APPEND
	}
	if flags&fcntl.O_SYNC != 0 {
		wf |= unix.O_SYNC
	}
	if flags&fcntl.O_DIRECTORY != 0 {
		wf |= unix.O_DIRECTORY
	}
	if flags&fcntl.O_NOFOLLOW != 0 {
		wf |= unix.O_NOFOLLOW
	}
	fd, err := unix.Open(GoString(pathname), wf, uint32(mode))
	if err != nil {
		if __ccgo_strace {
			trc("FAIL Xopen %q wf=%#x mode=%#o err=%v (%T)", GoString(pathname), wf, mode, err, err)
		}
		t.setErrno(err)
		return -1
	}
	openFlagsMu.Lock()
	openFlags[int32(fd)] = flags
	openPaths[int32(fd)] = GoString(pathname)
	openFlagsMu.Unlock()
	return int32(fd)
}

// off_t lseek(int fd, off_t offset, int whence);

func Xlseek(t *TLS, fd int32, offset types.Off_t, whence int32) types.Off_t {
	if __ccgo_strace {
		trc("t=%v fd=%v offset=%v whence=%v, (%v:)", t, fd, offset, whence, origin(2))
	}
	return types.Off_t(Xlseek64(t, fd, offset, whence))
}

func Xfsync(t *TLS, fd int32) int32 {
	if __ccgo_strace {
		trc("t=%v fd=%v, (%v:)", t, fd, origin(2))
	}
	if noFsync {
		// Simulate -DSQLITE_NO_SYNC for sqlite3 testfixture, see function full_sync in sqlite3.c
		return Xfstat(t, fd, uintptr(unsafe.Pointer(&fsyncStatbuf)))
	}

	if err := unix.Fsync(int(fd)); err != nil {
		if dmesgs {
			dmesg("%v: %v: %v FAIL", origin(1), fd, err)
		}
		t.setErrno(err)
		return -1
	}

	if dmesgs {
		dmesg("%v: %d: ok", origin(1), fd)
	}
	return 0
}

// long sysconf(int name);

func Xsysconf(t *TLS, name int32) long {
	if __ccgo_strace {
		trc("t=%v name=%v, (%v:)", t, name, origin(2))
	}
	switch name {
	case unistd.X_SC_PAGESIZE:
		return long(unix.Getpagesize())
	case unistd.X_SC_NPROCESSORS_ONLN, unistd.X_SC_NPROCESSORS_CONF:
		return long(runtime.NumCPU())
	case unistd.X_SC_GETPW_R_SIZE_MAX, unistd.X_SC_GETGR_R_SIZE_MAX:
		return 4096
	case unistd.X_SC_CLK_TCK:
		return 100
	case unistd.X_SC_OPEN_MAX:
		var rl unix.Rlimit
		if unix.Getrlimit(unix.RLIMIT_NOFILE, &rl) != nil {
			return 256
		}

		return long(rl.Cur)
	case unistd.X_SC_CHILD_MAX:
		return 266
	case unistd.X_SC_ARG_MAX:
		return 1048576
	case unistd.X_SC_PHYS_PAGES:
		// Unknown on wasip1: fall through to EINVAL below.
	case unistd.X_SC_LINE_MAX:
		return 2048
	case unistd.X_SC_LOGIN_NAME_MAX, unistd.X_SC_HOST_NAME_MAX, unistd.X_SC_TTY_NAME_MAX:
		return 255
	case unistd.X_SC_IOV_MAX:
		return 1024
	case unistd.X_SC_SYMLOOP_MAX:
		return 32
	case unistd.X_SC_NGROUPS_MAX:
		return 16
	case unistd.X_SC_STREAM_MAX:
		return 20
	case unistd.X_SC_TZNAME_MAX:
		return 255
	case unistd.X_SC_VERSION, unistd.X_SC_MONOTONIC_CLOCK:
		return 200112
	}

	t.setErrno(errno.EINVAL)
	return -1
}

// int close(int fd);

func Xclose(t *TLS, fd int32) int32 {
	if __ccgo_strace {
		trc("t=%v fd=%v, (%v:)", t, fd, origin(2))
	}
	if err := unix.Close(int(fd)); err != nil {
		t.setErrno(err)
		return -1
	}
	openFlagsMu.Lock()
	delete(openFlags, fd)
	delete(openPaths, fd)
	openFlagsMu.Unlock()
	return 0
}

// char *getcwd(char *buf, size_t size);

func Xgetcwd(t *TLS, buf uintptr, size types.Size_t) uintptr {
	cwd, err := unix.Getwd()
	if err != nil {
		t.setErrno(err)
		return 0
	}
	if types.Size_t(len(cwd)+1) > size {
		t.setErrno(errno.ERANGE)
		return 0
	}
	copy((*RawMem)(unsafe.Pointer(buf))[:size:size], cwd)
	return buf
}

// int fstat(int fd, struct stat *statbuf);

func Xfstat(t *TLS, fd int32, statbuf uintptr) int32 {
	if __ccgo_strace {
		trc("t=%v fd=%v statbuf=%v, (%v:)", t, fd, statbuf, origin(2))
	}
	return Xfstat64(t, fd, statbuf)
}

// int ftruncate(int fd, off_t length);

func Xftruncate(t *TLS, fd int32, length types.Off_t) int32 {
	if __ccgo_strace {
		trc("t=%v fd=%v length=%v, (%v:)", t, fd, length, origin(2))
	}
	if err := unix.Ftruncate(int(fd), int64(length)); err != nil {
		if dmesgs {
			dmesg("%v: fd %d: %v FAIL", origin(1), fd, err)
		}
		t.setErrno(err)
		return -1
	}

	if dmesgs {
		dmesg("%v: %d %#x: ok", origin(1), fd, length)
	}
	return 0
}

// int fcntl(int fd, int cmd, ... /* arg */ );

func Xfcntl(t *TLS, fd, cmd int32, args uintptr) int32 {
	if __ccgo_strace {
		trc("t=%v cmd=%v args=%v, (%v:)", t, cmd, args, origin(2))
	}
	return Xfcntl64(t, fd, cmd, args)
}

// ssize_t read(int fd, void *buf, size_t count);

func Xread(t *TLS, fd int32, buf uintptr, count types.Size_t) types.Ssize_t {
	if __ccgo_strace {
		trc("t=%v fd=%v buf=%v count=%v, (%v:)", t, fd, buf, count, origin(2))
	}
	var n int
	var err error
	switch {
	case count == 0:
		n, err = unix.Read(int(fd), nil)
	default:
		n, err = unix.Read(int(fd), (*RawMem)(unsafe.Pointer(buf))[:count:count])
		if dmesgs && err == nil {
			dmesg("%v: fd %v, count %#x, n %#x\n%s", origin(1), fd, count, n, hex.Dump((*RawMem)(unsafe.Pointer(buf))[:n:n]))
		}
	}
	if err != nil {
		if dmesgs {
			dmesg("%v: fd %v, %v FAIL", origin(1), fd, err)
		}
		t.setErrno(err)
		return -1
	}

	if dmesgs {
		dmesg("%v: ok", origin(1))
	}
	return types.Ssize_t(n)
}

// ssize_t write(int fd, const void *buf, size_t count);

func Xwrite(t *TLS, fd int32, buf uintptr, count types.Size_t) types.Ssize_t {
	if __ccgo_strace {
		trc("t=%v fd=%v buf=%v count=%v, (%v:)", t, fd, buf, count, origin(2))
	}
	var n int
	var err error
	switch {
	case count == 0:
		n, err = unix.Write(int(fd), nil)
	default:
		n, err = unix.Write(int(fd), (*RawMem)(unsafe.Pointer(buf))[:count:count])
		if dmesgs {
			dmesg("%v: fd %v, count %#x\n%s", origin(1), fd, count, hex.Dump((*RawMem)(unsafe.Pointer(buf))[:count:count]))
		}
	}
	if err != nil {
		if dmesgs {
			dmesg("%v: %v FAIL", origin(1), err)
		}
		t.setErrno(err)
		return -1
	}

	if dmesgs {
		dmesg("%v: ok", origin(1))
	}
	return types.Ssize_t(n)
}

// int fchmod(int fd, mode_t mode);

func Xfchmod(t *TLS, fd int32, mode types.Mode_t) int32 {
	if __ccgo_strace {
		trc("t=%v fd=%v mode=%v, (%v:)", t, fd, mode, origin(2))
	}
	if err := unix.Fchmod(int(fd), uint32(mode)); err != nil {
		if dmesgs {
			dmesg("%v: %d %#o: %v FAIL", origin(1), fd, mode, err)
		}
		t.setErrno(err)
		return -1
	}

	if dmesgs {
		dmesg("%v: %d %#o: ok", origin(1), fd, mode)
	}
	return 0
}

// int fchown(int fd, uid_t owner, gid_t group);

func Xfchown(t *TLS, fd int32, owner types.Uid_t, group types.Gid_t) int32 {
	t.setErrno(errno.ENOSYS)
	return -1

}

// uid_t geteuid(void);

func Xgeteuid(t *TLS) types.Uid_t {
	if __ccgo_strace {
		trc("t=%v, (%v:)", t, origin(2))
	}
	r := types.Uid_t(unix.Geteuid())
	if dmesgs {
		dmesg("%v: %v", origin(1), r)
	}
	return r
}

// void *mmap(void *addr, size_t length, int prot, int flags, int fd, off_t offset);

func Xmmap(t *TLS, addr uintptr, length types.Size_t, prot, flags, fd int32, offset types.Off_t) uintptr {
	// wasip1 has no mmap. One exception: SQLite's WAL shared-memory index
	// (-shm file) is accessed through a MAP_SHARED mapping that, in a
	// single-process guest, can be emulated with a heap buffer shared
	// between mappings of the same file region and flushed back on the
	// last munmap. Real mmap would provide crash coherence via the page
	// cache; here a killed guest leaves a stale -shm file, which WAL
	// recovery rebuilds from the -wal file on next open.
	const mapShared = 1 // darwin MAP_SHARED
	if fd < 0 || flags&mapShared == 0 {
		t.setErrno(errno.ENODEV)
		return ^uintptr(0)
	}
	openFlagsMu.Lock()
	path := openPaths[fd]
	openFlagsMu.Unlock()
	if !strings.HasSuffix(path, "-shm") {
		t.setErrno(errno.ENODEV)
		return ^uintptr(0)
	}
	var ks unix.Stat_t
	if err := unix.Fstat(int(fd), &ks); err != nil {
		t.setErrno(err)
		return ^uintptr(0)
	}
	key := shmMapKey{dev: ks.Dev, ino: ks.Ino, off: int64(offset), length: int64(length)}
	shmMu.Lock()
	defer shmMu.Unlock()
	if r, ok := shmMaps[key]; ok {
		r.refs++
		return r.base
	}
	// Take our own fd for the registry's pread/pwrite: syscall.Dup is
	// ENOSYS on wasip1, and sqlite may close its shm fd before the last
	// munmap flush in multi-connection setups.
	ioFd, err := unix.Open(path, unix.O_RDWR, 0)
	if err != nil {
		t.setErrno(err)
		return ^uintptr(0)
	}
	buf := make([]byte, length)
	for read := 0; read < len(buf); {
		n, err := unix.Pread(ioFd, buf[read:], int64(offset)+int64(read))
		if n > 0 {
			read += n
		}
		if err != nil || n == 0 {
			break
		}
	}
	r := &shmMapping{key: key, base: uintptr(unsafe.Pointer(&buf[0])), buf: buf, fd: int32(ioFd), refs: 1}
	shmMaps[key] = r
	shmByAddr[r.base] = r
	return r.base
}

// int munmap(void *addr, size_t length);

func Xmunmap(t *TLS, addr uintptr, length types.Size_t) int32 {
	shmMu.Lock()
	defer shmMu.Unlock()
	r, ok := shmByAddr[addr]
	if !ok {
		t.setErrno(errno.ENODEV)
		return -1
	}
	r.refs--
	if r.refs > 0 {
		return 0
	}
	// Last reference: flush the region back to the -shm file.
	for written := 0; written < len(r.buf); {
		n, err := unix.Pwrite(int(r.fd), r.buf[written:], r.key.off+int64(written))
		if n > 0 {
			written += n
		}
		if err != nil {
			unix.Close(int(r.fd))
			delete(shmMaps, r.key)
			delete(shmByAddr, r.base)
			t.setErrno(err)
			return -1
		}
		if n == 0 {
			break
		}
	}
	unix.Close(int(r.fd))
	delete(shmMaps, r.key)
	delete(shmByAddr, r.base)
	return 0
}

// int gettimeofday(struct timeval *tv, struct timezone *tz);

func Xgettimeofday(t *TLS, tv, tz uintptr) int32 {
	if __ccgo_strace {
		trc("t=%v tz=%v, (%v:)", t, tz, origin(2))
	}
	if tz != 0 {
		// struct timezone is obsolete, report no offset and no DST.
		*(*[2]int32)(unsafe.Pointer(tz)) = [2]int32{}
	}
	if tv == 0 {
		return 0
	}

	var tvs unix.Timeval
	err := unix.Gettimeofday(&tvs)
	if err != nil {
		if dmesgs {
			dmesg("%v: %v FAIL", origin(1), err)
		}
		t.setErrno(err)
		return -1
	}

	*(*unix.Timeval)(unsafe.Pointer(tv)) = tvs
	return 0
}

// int getsockopt(int sockfd, int level, int optname, void *optval, socklen_t *optlen);

func Xgetsockname(t *TLS, sockfd int32, addr, addrlen uintptr) int32 {
	t.setErrno(errno.ENOSYS)
	return -1

}

// int select(int nfds, fd_set *readfds, fd_set *writefds, fd_set *exceptfds, struct timeval *timeout);

func Xsocket(t *TLS, domain, type1, protocol int32) int32 {
	t.setErrno(errno.ENOSYS)
	return -1

}

// int bind(int sockfd, const struct sockaddr *addr, socklen_t addrlen);

func Xconnect(t *TLS, sockfd int32, addr uintptr, addrlen uint32) int32 {
	t.setErrno(errno.ENOSYS)
	return -1

}

// int listen(int sockfd, int backlog);

func Xgetpid(t *TLS) int32 {
	if __ccgo_strace {
		trc("t=%v, (%v:)", t, origin(2))
	}
	r := int32(os.Getpid())
	if dmesgs {
		dmesg("%v: %v", origin(1), r)
	}
	return r
}

// int system(const char *command);

func Xdlopen(t *TLS, filename uintptr, flags int32) uintptr {
	t.setErrno(errno.ENOSYS)
	return 0
}

// char *dlerror(void);

func Xdlerror(t *TLS) uintptr {
	return 0
}

// int dlclose(void *handle);

func Xdlclose(t *TLS, handle uintptr) int32 {
	t.setErrno(errno.ENOSYS)
	return -1

}

// void *dlsym(void *handle, const char *symbol);

func Xdlsym(t *TLS, handle, symbol uintptr) uintptr {
	t.setErrno(errno.ENOSYS)
	return 0
}

// void perror(const char *s);

func Xabort(t *TLS) {
	if __ccgo_strace {
		trc("t=%v, (%v:)", t, origin(2))
	}
	if dmesgs {
		dmesg("%v:", origin(1))
	}
	p := Xcalloc(t, 1, types.Size_t(unsafe.Sizeof(signal.Sigaction{})))
	if p == 0 {
		panic("OOM")
	}

	(*signal.Sigaction)(unsafe.Pointer(p)).F__sigaction_u.F__sa_handler = signal.SIG_DFL
	Xsigaction(t, signal.SIGABRT, p, 0)
	Xfree(t, p)
	unix.Kill(unix.Getpid(), unix.Signal(signal.SIGABRT))
	panic(todo("unrechable"))
}

// int fflush(FILE *stream);

func Xfclose(t *TLS, stream uintptr) int32 {
	if __ccgo_strace {
		trc("t=%v stream=%v, (%v:)", t, stream, origin(2))
	}
	r := file(stream).close(t)
	if r != 0 {
		if dmesgs {
			dmesg("%v: %v FAIL", origin(1), r)
		}
		t.setErrno(r)
		return stdio.EOF
	}

	if dmesgs {
		dmesg("%v: ok", origin(1))
	}
	return 0
}

// int fputc(int c, FILE *stream);

func Xfputc(t *TLS, c int32, stream uintptr) int32 {
	if __ccgo_strace {
		trc("t=%v c=%v stream=%v, (%v:)", t, c, stream, origin(2))
	}
	file(stream).mu().Lock()
	defer file(stream).mu().Unlock()

	file(stream).unread()
	if _, err := fwrite(file(stream).fd(), []byte{byte(c)}); err != nil {
		return stdio.EOF
	}

	return int32(byte(c))
}

// int fseek(FILE *stream, long offset, int whence);

func fcntlCmdStr(cmd int32) string {
	switch cmd {
	case fcntl.F_GETOWN:
		return "F_GETOWN"
	case fcntl.F_SETLK:
		return "F_SETLK"
	case fcntl.F_GETLK:
		return "F_GETLK"
	case fcntl.F_SETFD:
		return "F_SETFD"
	case fcntl.F_GETFD:
		return "F_GETFD"
	default:
		return fmt.Sprintf("cmd(%d)", cmd)
	}
}

// // struct __float2 { float __sinval; float __cosval; };
// // struct __double2 { double __sinval; double __cosval; };
// //
// // extern struct __float2 __sincosf_stret(float);
// // extern struct __double2 __sincos_stret(double);
// // extern struct __float2 __sincospif_stret(float);
// // extern struct __double2 __sincospi_stret(double);
//
// type X__float2 struct{ F__sinval, F__cosval float32 }
// type X__double2 struct{ F__sinval, F__cosval float32 }
//
// func X__sincosf_stret(*TLS, float32) X__float2 {
// 	panic(todo(""))
// }
//
// func X__sincos_stret(*TLS, float64) X__double2 {
// 	panic(todo(""))
// }
//
// func X__sincospif_stret(*TLS, float32) X__float2 {
// 	panic(todo(""))
// }
//
// func X__sincospi_stret(*TLS, float64) X__double2 {
// 	panic(todo(""))
// }

// ssize_t pwrite(int fd, const void *buf, size_t count, off_t offset);

func Xpwrite(t *TLS, fd int32, buf uintptr, count types.Size_t, offset types.Off_t) types.Ssize_t {
	if __ccgo_strace {
		trc("t=%v fd=%v buf=%v count=%v offset=%v, (%v:)", t, fd, buf, count, offset, origin(2))
	}
	var n int
	var err error
	switch {
	case count == 0:
		n, err = unix.Pwrite(int(fd), nil, int64(offset))
	default:
		n, err = unix.Pwrite(int(fd), (*RawMem)(unsafe.Pointer(buf))[:count:count], int64(offset))
		if dmesgs {
			dmesg("%v: fd %v, off %#x, count %#x\n%s", origin(1), fd, offset, count, hex.Dump((*RawMem)(unsafe.Pointer(buf))[:count:count]))
		}
	}
	if err != nil {
		if dmesgs {
			dmesg("%v: %v FAIL", origin(1), err)
		}
		t.setErrno(err)
		return -1
	}

	if dmesgs {
		dmesg("%v: ok", origin(1))
	}
	return types.Ssize_t(n)
}

// char***_NSGetEnviron()

func Xrmdir(t *TLS, pathname uintptr) int32 {
	if __ccgo_strace {
		trc("t=%v pathname=%v, (%v:)", t, pathname, origin(2))
	}
	if err := unix.Rmdir(GoString(pathname)); err != nil {
		if dmesgs {
			dmesg("%v: %v FAIL", origin(1), err)
		}
		t.setErrno(err)
		return -1
	}

	if dmesgs {
		dmesg("%v: ok", origin(1))
	}
	return 0
}

// uint64_t mach_absolute_time(void);

type darwin_mutexattr_t struct {
	sig int64
	x   [8]byte
}

type darwin_mutex_t struct {
	sig int64
	x   [65]byte
}

func X__ccgo_pthreadMutexattrGettype(tls *TLS, a uintptr) int32 {
	if __ccgo_strace {
		trc("tls=%v a=%v, (%v:)", tls, a, origin(2))
	}
	return (int32((*darwin_mutexattr_t)(unsafe.Pointer(a)).x[4] >> 2 & 3))
}

func X__ccgo_getMutexType(tls *TLS, m uintptr) int32 {
	if __ccgo_strace {
		trc("tls=%v m=%v, (%v:)", tls, m, origin(2))
	}
	return (int32((*darwin_mutex_t)(unsafe.Pointer(m)).x[4] >> 2 & 3))
}

func X__ccgo_pthreadAttrGetDetachState(tls *TLS, a uintptr) int32 {
	if __ccgo_strace {
		trc("tls=%v a=%v, (%v:)", tls, a, origin(2))
	}
	return (*pthreadAttr)(unsafe.Pointer(a)).detachState
}

func Xpthread_mutexattr_destroy(tls *TLS, a uintptr) int32 {
	if __ccgo_strace {
		trc("tls=%v a=%v, (%v:)", tls, a, origin(2))
	}
	return 0
}

func Xpthread_mutexattr_init(tls *TLS, a uintptr) int32 {
	if __ccgo_strace {
		trc("tls=%v a=%v, (%v:)", tls, a, origin(2))
	}
	*(*darwin_mutexattr_t)(unsafe.Pointer(a)) = darwin_mutexattr_t{}
	return 0
}

func Xpthread_mutexattr_settype(tls *TLS, a uintptr, type1 int32) int32 {
	if __ccgo_strace {
		trc("tls=%v a=%v type1=%v, (%v:)", tls, a, type1, origin(2))
	}
	if uint32(type1) > uint32(2) {
		return errno.EINVAL
	}
	(*darwin_mutexattr_t)(unsafe.Pointer(a)).x[4] = byte(type1 << 2)
	return 0
}

// ssize_t writev(int fd, const struct iovec *iov, int iovcnt);

func X__sincosf_stret(t *TLS, f float32) struct{ F__sinval, F__cosval float32 } {
	panic(todo(""))
}

// struct __double2 { double __sinval; double __cosval; };

// struct __double2 __sincos_stret(double);

func X__sincos_stret(t *TLS, f float64) struct{ F__sinval, F__cosval float64 } {
	panic(todo(""))
}

// struct __float2 __sincospif_stret(float);

func X__sincospif_stret(t *TLS, f float32) struct{ F__sinval, F__cosval float32 } {
	panic(todo(""))
}

// struct _double2 __sincospi_stret(double);

func X__sincospi_stret(t *TLS, f float64) struct{ F__sinval, F__cosval float64 } {
	panic(todo(""))
}

// int	__srget(FILE *);

func Xnanosleep(t *TLS, req, rem uintptr) int32 {
	if __ccgo_strace {
		trc("t=%v rem=%v, (%v:)", t, rem, origin(2))
	}
	v := *(*ctime.Timespec)(unsafe.Pointer(req))
	gotime.Sleep(gotime.Second*gotime.Duration(v.Ftv_sec) + gotime.Duration(v.Ftv_nsec))
	return 0
}

// // void malloc_set_zone_name(malloc_zone_t *zone, const char *name)
// func Xmalloc_set_zone_name(t *TLS, zone, name uintptr) {
// 	if __ccgo_strace {
// 		trc("t=%v zone=%v name=%v, (%v:)", t, zone, name, origin(2))
// 	}
// 	// nop
// }

// size_t malloc_size(const void *ptr);

func Xsigaction(t *TLS, signum int32, act, oldact uintptr) int32 {
	// Signals are never delivered on wasip1.
	return 0
}

// int fcntl(int fd, int cmd, ... /* arg */ );

func Xfcntl64(t *TLS, fd, cmd int32, args uintptr) (r int32) {
	switch cmd {
	case fcntl.F_GETLK:
		// No other processes exist: report the lock free.
		p := *(*uintptr)(unsafe.Pointer(args))
		fl := (*fcntl.Flock)(unsafe.Pointer(p))
		*fl = fcntl.Flock{}
		fl.Fl_type = int16(fcntl.F_UNLCK)
		return 0
	case fcntl.F_SETLK, fcntl.F_SETLKW:
		// Single-process locking: no-op success.
		return 0
	case fcntl.F_GETFL, fcntl.F_FULLFSYNC:
		openFlagsMu.Lock()
		fl, ok := openFlags[fd]
		openFlagsMu.Unlock()
		if !ok {
			fl = fcntl.O_RDWR
		}
		return fl
	case fcntl.F_GETFD:
		return 0
	case fcntl.F_SETFD, fcntl.F_SETFL:
		return 0
	case fcntl.F_DUPFD, fcntl.F_DUPFD_CLOEXEC:
		nfd, err := unix.Dup(int(fd))
		if err != nil {
			t.setErrno(err)
			return -1
		}
		return int32(nfd)
	default:
		t.setErrno(errno.ENOSYS)
		return -1
	}
}

// int lstat(const char *pathname, struct stat *statbuf);

func Xlstat64(t *TLS, pathname, statbuf uintptr) int32 {
	var ks unix.Stat_t
	if err := unix.Lstat(GoString(pathname), &ks); err != nil {
		t.setErrno(err)
		return -1
	}
	fillStat64(statbuf, &ks)
	return 0
}

// int stat(const char *pathname, struct stat *statbuf);

func Xstat64(t *TLS, pathname, statbuf uintptr) int32 {
	var ks unix.Stat_t
	if err := unix.Stat(GoString(pathname), &ks); err != nil {
		t.setErrno(err)
		return -1
	}
	fillStat64(statbuf, &ks)
	return 0
}

// int fstatfs(int fd, struct statfs *buf);

func Xfstatfs(t *TLS, fd int32, buf uintptr) int32 {
	// wasip1 has no statfs. Report a local filesystem: zeroed darwin
	// struct statfs (2168 bytes) with Ff_bsize=4096 at offset 0 and
	// Ff_flags=MNT_LOCAL (0x1000) at offset 64. SQLite aborts the open
	// with SQLITE_IOERR if fstatfs fails, and uses proxy locking when
	// MNT_LOCAL is absent.
	b := (*RawMem)(unsafe.Pointer(buf))[:2168:2168]
	for i := range b[:2168] {
		b[i] = 0
	}
	*(*uint32)(unsafe.Pointer(buf)) = 4096
	*(*uint32)(unsafe.Pointer(buf + 64)) = 0x1000
	return 0
}

// int statfs(const char *path, struct statfs *buf);

func Xstatfs(t *TLS, path uintptr, buf uintptr) int32 {
	// wasip1 has no statfs. Report a local filesystem: zeroed darwin
	// struct statfs (2168 bytes) with Ff_bsize=4096 at offset 0 and
	// Ff_flags=MNT_LOCAL (0x1000) at offset 64. SQLite aborts the open
	// with SQLITE_IOERR if fstatfs fails, and uses proxy locking when
	// MNT_LOCAL is absent.
	b := (*RawMem)(unsafe.Pointer(buf))[:2168:2168]
	for i := range b[:2168] {
		b[i] = 0
	}
	*(*uint32)(unsafe.Pointer(buf)) = 4096
	*(*uint32)(unsafe.Pointer(buf + 64)) = 0x1000
	return 0
}

// int fstat(int fd, struct stat *statbuf);

func Xfstat64(t *TLS, fd int32, statbuf uintptr) int32 {
	var ks unix.Stat_t
	if err := unix.Fstat(int(fd), &ks); err != nil {
		t.setErrno(err)
		return -1
	}
	fillStat64(statbuf, &ks)
	return 0
}

// off64_t lseek64(int fd, off64_t offset, int whence);

func Xlseek64(t *TLS, fd int32, offset types.Off_t, whence int32) types.Off_t {
	if __ccgo_strace {
		trc("t=%v fd=%v offset=%v whence=%v, (%v:)", t, fd, offset, whence, origin(2))
	}
	n, err := unix.Seek(int(fd), int64(offset), int(whence))
	if err != nil {
		if dmesgs {
			dmesg("%v: %v FAIL", origin(1), err)
		}
		t.setErrno(err)
		return -1
	}

	if dmesgs {
		dmesg("%v: ok", origin(1))
	}
	return types.Off_t(n)
}

// int utime(const char *filename, const struct utimbuf *times);

func Xtime(t *TLS, tloc uintptr) types.Time_t {
	if __ccgo_strace {
		trc("t=%v tloc=%v, (%v:)", t, tloc, origin(2))
	}
	n := time.Now().UTC().Unix()
	if tloc != 0 {
		*(*types.Time_t)(unsafe.Pointer(tloc)) = types.Time_t(n)
	}
	return types.Time_t(n)
}

// // int getrlimit(int resource, struct rlimit *rlim);
// func Xgetrlimit64(t *TLS, resource int32, rlim uintptr) int32 {
// 	if _, _, err := unix.Syscall(unix.SYS_GETRLIMIT, uintptr(resource), uintptr(rlim), 0); err != 0 {
// 		t.setErrno(err)
// 		return -1
// 	}
//
// 	return 0
// }

// int mkdir(const char *path, mode_t mode);

func Xmkdir(t *TLS, path uintptr, mode types.Mode_t) int32 {
	if __ccgo_strace {
		trc("t=%v path=%v mode=%v, (%v:)", t, path, mode, origin(2))
	}
	if err := unix.Mkdir(GoString(path), uint32(mode)); err != nil {
		if dmesgs {
			dmesg("%v: %q: %v FAIL", origin(1), GoString(path), err)
		}
		t.setErrno(err)
		return -1
	}

	if dmesgs {
		dmesg("%v: %q: ok", origin(1), GoString(path))
	}
	return 0
}

// int symlink(const char *target, const char *linkpath);

func Xutimes(t *TLS, filename, times uintptr) int32 {
	var ts []unix.Timespec
	if times != 0 {
		ts = make([]unix.Timespec, 2)
		for i := range ts {
			tv := *(*unix.Timeval)(unsafe.Pointer(times + uintptr(i)*unsafe.Sizeof(unix.Timeval{})))
			ts[i] = unix.Timespec{Sec: tv.Sec, Nsec: tv.Usec * 1000}
		}
	}
	if err := unix.UtimesNano(GoString(filename), ts); err != nil {
		t.setErrno(err)
		return -1
	}
	return 0
}

// int unlink(const char *pathname);

func Xunlink(t *TLS, pathname uintptr) int32 {
	if __ccgo_strace {
		trc("t=%v pathname=%v, (%v:)", t, pathname, origin(2))
	}
	if err := unix.Unlink(GoString(pathname)); err != nil {
		if dmesgs {
			dmesg("%v: %q: %v", origin(1), GoString(pathname), err)
		}
		t.setErrno(err)
		return -1
	}

	if dmesgs {
		dmesg("%v: ok", origin(1))
	}
	return 0
}

// int access(const char *pathname, int mode);

func Xaccess(t *TLS, pathname uintptr, mode int32) int32 {
	var ks unix.Stat_t
	if err := unix.Stat(GoString(pathname), &ks); err != nil {
		t.setErrno(err)
		return -1
	}
	// wasip1 has no uid/gid: check against owner bits only.
	ok := true
	switch {
	case mode&unistd.X_OK != 0 && ks.Mode&0100 == 0:
		ok = false
	case mode&unistd.W_OK != 0 && ks.Mode&0200 == 0:
		ok = false
	case mode&unistd.R_OK != 0 && ks.Mode&0400 == 0:
		ok = false
	}
	if !ok {
		t.setErrno(errno.EACCES)
		return -1
	}
	return 0
}

// int rename(const char *oldpath, const char *newpath);

func Xrename(t *TLS, oldpath, newpath uintptr) int32 {
	if __ccgo_strace {
		trc("t=%v newpath=%v, (%v:)", t, newpath, origin(2))
	}
	if err := unix.Rename(GoString(oldpath), GoString(newpath)); err != nil {
		if dmesgs {
			dmesg("%v: %v FAIL", origin(1), err)
		}
		t.setErrno(err)
		return -1
	}

	if dmesgs {
		dmesg("%v: ok", origin(1))
	}
	return 0
}

// int mknod(const char *pathname, mode_t mode, dev_t dev);

func Xreadlink(t *TLS, path, buf uintptr, bufsize types.Size_t) types.Ssize_t {
	if __ccgo_strace {
		trc("t=%v buf=%v bufsize=%v, (%v:)", t, buf, bufsize, origin(2))
	}
	var n int
	var err error
	switch {
	case buf == 0 || bufsize == 0:
		n, err = unix.Readlink(GoString(path), nil)
	default:
		n, err = unix.Readlink(GoString(path), (*RawMem)(unsafe.Pointer(buf))[:bufsize:bufsize])
	}
	if err != nil {
		if dmesgs {
			dmesg("%v: %v FAIL", err)
		}
		t.setErrno(err)
		return -1
	}

	if dmesgs {
		dmesg("%v: ok")
	}
	return types.Ssize_t(n)
}

// FILE *fopen64(const char *pathname, const char *mode);

func Xfopen64(t *TLS, pathname, mode uintptr) uintptr {
	if __ccgo_strace {
		trc("t=%v mode=%v, (%v:)", t, mode, origin(2))
	}
	m := strings.ReplaceAll(GoString(mode), "b", "")
	var flags int
	switch m {
	case "r":
		flags = fcntl.O_RDONLY
	case "r+":
		flags = fcntl.O_RDWR
	case "w":
		flags = fcntl.O_WRONLY | fcntl.O_CREAT | fcntl.O_TRUNC
	case "w+":
		flags = fcntl.O_RDWR | fcntl.O_CREAT | fcntl.O_TRUNC
	case "a":
		flags = fcntl.O_WRONLY | fcntl.O_CREAT | fcntl.O_APPEND
	case "a+":
		flags = fcntl.O_RDWR | fcntl.O_CREAT | fcntl.O_APPEND
	default:
		panic(m)
	}
	fd, err := unix.Open(GoString(pathname), int(flags), 0666)
	if err != nil {
		if dmesgs {
			dmesg("%v: %q %q: %v FAIL", origin(1), GoString(pathname), GoString(mode), err)
		}
		t.setErrno(err)
		return 0
	}

	if dmesgs {
		dmesg("%v: %q %q: fd %v", origin(1), GoString(pathname), GoString(mode), fd)
	}
	if p := newFile(t, int32(fd)); p != 0 {
		return p
	}

	panic("OOM")
}

func Xpread(t *TLS, fd int32, buf uintptr, count types.Size_t, offset types.Off_t) types.Ssize_t {
	if __ccgo_strace {
		trc("t=%v fd=%v buf=%v count=%v offset=%v, (%v:)", t, fd, buf, count, offset, origin(2))
	}
	var n int
	var err error
	switch {
	case count == 0:
		n, err = unix.Pread(int(fd), nil, int64(offset))
	default:
		n, err = unix.Pread(int(fd), (*RawMem)(unsafe.Pointer(buf))[:count:count], int64(offset))
		// 		if dmesgs && err == nil {
		// 			dmesg("%v: fd %v, off %#x, count %#x, n %#x\n%s", origin(1), fd, offset, count, n, hex.Dump((*RawMem)(unsafe.Pointer(buf))[:n:n]))
		// 		}
	}
	if err != nil {
		// if dmesgs {
		// 	dmesg("%v: %v FAIL", origin(1), err)
		// }
		t.setErrno(err)
		return -1
	}

	// if dmesgs {
	// 	dmesg("%v: ok", origin(1))
	// }
	return types.Ssize_t(n)
}

// // malloc_zone_t * malloc_create_zone(vm_size_t start_size, unsigned flags);
// func Xmalloc_create_zone(t *TLS, start_size types.Size_t, flags uint32) uintptr {
// 	if __ccgo_strace {
// 		trc("t=%v start_size=%v flags=%v, (%v:)", t, start_size, flags, origin(2))
// 	}
// 	panic(todo(""))
// }
//
// // void * malloc_zone_malloc(malloc_zone_t *zone, size_t size);
// func Xmalloc_zone_malloc(t *TLS, zone uintptr, size types.Size_t) uintptr {
// 	if __ccgo_strace {
// 		trc("t=%v zone=%v size=%v, (%v:)", t, zone, size, origin(2))
// 	}
// 	if zone == defaultZone {
// 		return Xmalloc(t, size)
// 	}
//
// 	panic(todo(""))
// }
//
// // malloc_zone_t *  malloc_default_zone(void);
// func Xmalloc_default_zone(t *TLS) uintptr {
// 	if __ccgo_strace {
// 		trc("t=%v (%v:)", t, origin(2))
// 	}
// 	return defaultZone
// }
//
// // void malloc_zone_free(malloc_zone_t *zone, void *ptr);
// func Xmalloc_zone_free(t *TLS, zone, ptr uintptr) {
// 	if __ccgo_strace {
// 		trc("t=%v zone=%v ptr=%v, (%v:)", t, zone, ptr, origin(2))
// 	}
//
// 	if zone == defaultZone {
// 		Xfree(t, ptr)
// 		return
// 	}
//
// 	panic(todo(""))
// }
//
// // void * malloc_zone_realloc(malloc_zone_t *zone, void *ptr, size_t size);
// func Xmalloc_zone_realloc(t *TLS, zone, ptr uintptr, size types.Size_t) uintptr {
// 	if __ccgo_strace {
// 		trc("t=%v zone=%v ptr=%v size=%v, (%v:)", t, zone, ptr, size, origin(2))
// 	}
// 	panic(todo(""))
// }

// int sysctlbyname(const char *name, void *oldp, size_t *oldlenp, void *newp, size_t newlen);

func Xconfstr(t *TLS, name int32, buf uintptr, size types.Size_t) types.Size_t {
	if __ccgo_strace {
		trc("t=%v name=%v buf=%v size=%v, (%v:)", t, name, buf, size, origin(2))
	}
	var s string
	switch name {
	case unistd.X_CS_PATH:
		s = "/usr/bin:/bin"
		if runtime.GOOS == "darwin" {
			s = "/usr/bin:/bin:/usr/sbin:/sbin"
		}
	default:
		t.setErrno(errno.EINVAL)
		return 0
	}

	if buf != 0 && size != 0 {
		n := types.Size_t(copy(unsafe.Slice((*byte)(unsafe.Pointer(buf)), size), s))
		if n == size {
			n--
		}
		*(*byte)(unsafe.Pointer(buf + uintptr(n))) = 0
	}
	return types.Size_t(len(s) + 1)
}

// Keep these outside of the var block otherwise go generate will miss them.
var X__stderrp = Xstderr
var X__stdinp = Xstdin
var X__stdoutp = Xstdout

func AtomicLoadNUint8(ptr uintptr, memorder int32) uint8 {
	return byte(a_load_8(ptr))
}
