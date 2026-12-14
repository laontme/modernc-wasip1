# modernc libc/sqlite wasip1 (wasm) port

Forks of `modernc.org/libc` v1.80.1, `modernc.org/sqlite` v1.64.0 and
`modernc.org/memory` v1.12.1 with a wasip1/wasm port, in one repo as three
module subdirectories (`libc/`, `sqlite/`, `memory/`; module paths renamed
to `github.com/laontme/modernc-wasip1/<m>`). Consumers replace the upstream
paths, e.g.:

```
replace modernc.org/libc => github.com/laontme/modernc-wasip1/libc v0.0.0-20261215000000-000000000000
replace modernc.org/sqlite => github.com/laontme/modernc-wasip1/sqlite v0.0.0-20261215000000-000000000000
replace modernc.org/memory => github.com/laontme/modernc-wasip1/memory v0.0.0-20261215000000-000000000000
```

Working proof that `modernc.org/libc` v1.80.1 + `modernc.org/sqlite` v1.64.0
build and run for `GOOS=wasip1 GOARCH=wasm`. See
`emmux/wiki/wasm-modernc-wasip1-port-handoff.md` for the plan this implements.

## Approach: graft darwin/arm64, translate at the boundary

ccgo/cc have no wasm target model, so the generated code cannot be
regenerated for wasip1 yet. Instead this port reuses the darwin/arm64
(LP64, little-endian) generated files — Go's wasm port uses 8-byte pointers
(`PtrSize = 4 << (^uintptr(0) >> 63)` in GOROOT), so LP64 layouts match —
and translates at the syscall boundary in hand-written glue:

- `libc/*_wasip1_wasm.go` (27 subpackages) + `libc/musl_wasip1_wasm.go`:
  byte-identical grafts of the `*_darwin_arm64.go` generated files.
- `libc/libc_wasip1_glue.go`: the ~93 glue functions actually referenced by
  generic libc + musl subset + sqlite, extracted from `libc_darwin.go`,
  `libc_darwin_arm64.go`, `libc_unix{,1,3}.go` with `golang.org/x/sys/unix`
  aliased to stdlib `syscall`, plus wasip1 amendments (below).
- `libc/libc_wasip1_errno.go`: generated WASI→darwin errno table; installed
  via a hook in `etc.go` (`syscallErrnoTranslate`, identity by default).
- `libc/libc_wasip1_wasm.go`: byte atomics (as in `libc_amd64.go`).
- `sqlite/lib/sqlite_wasip1_wasm.go`: graft of `sqlite_darwin_arm64.go`;
  `sqlite_g_*.go` build tags gain `|| wasip1` wherever they include darwin/arm64.
- `memory/` (modernc.org/memory v1.12.1 fork): `mmap_wasip1.go` carves
  regions from the Go heap (never moved by the GC) tracked in a live table;
  `decommit_wasip1.go` disables decommit; `unix` backends excluded on wasip1.

Boundary translations in the glue:

- `Xopen`: darwin open flags → Go wasip1 flags (O_CREAT/O_EXCL/O_TRUNC/
  O_APPEND/O_SYNC/O_DIRECTORY/O_NOFOLLOW); O_NONBLOCK/O_CLOEXEC dropped.
  Open flags are remembered per fd for `fcntl(F_GETFL)`.
- `Xfstat64/Xstat64/Xlstat64`: convert `syscall.Stat_t` (ns times) into the
  darwin `struct stat` layout.
- `Xfstatfs/Xstatfs`: succeed with a zeroed darwin statfs + `MNT_LOCAL`.
  (SQLite aborts open with SQLITE_IOERR when fstatfs fails, and engages
  proxy locking when MNT_LOCAL is absent — both learned the hard way.)
- `setErrno`: WASI errno numbers → darwin numbers (table above), so the
  darwin-generated sqlite code sees the errno values it was compiled with.

Deliberate stubs (all documented at the function):

| Operation | Behavior |
|---|---|
| mmap/munmap | ENODEV, **except** WAL `-shm` regions (see WAL note) |
| flock, fcntl F_SETLK/F_SETLKW | no-op success (single process) |
| fcntl F_GETLK | reports lock free |
| sockets (socket/connect/getsockname) | ENOSYS |
| dlopen/dlsym/dlclose/dlerror, fsctl | ENOSYS / NULL |
| sigaction | success no-op (signals never delivered) |
| futimes | ENOSYS (no fd-based utimes in Go wasip1 syscall) |
| fchown | ENOSYS |

WAL works within a single guest process: `Xmmap` emulates MAP_SHARED for
`-shm` files with a heap buffer shared between mappings of the same region
(keyed by dev/ino/offset), pread-filled at map time and written back on
the last munmap (the unix VFS never calls msync/madvise). Verified:
single-connection round-trip across restarts, two `sql.DB` handles seeing
each other's commits, checkpoint(TRUNCATE), and crash recovery (guest
exits after commit without close; next open recovers from `-wal` despite
the stale `-shm`). Caveats: `-shm` on disk is only updated at unmap, and
the emulation is single-process by construction — which is all a wasip1
guest can be. Non-WAL mmap (e.g. `PRAGMA mmap_size`) still returns ENODEV.
Multi-process locking semantics are not provided.

## Build and test

```sh
# from a consumer module with the replaces above:
GOOS=wasip1 GOARCH=wasm CGO_ENABLED=0 go build modernc.org/sqlite
```

Verified 2026-12-15: file-backed create/insert/update/query round-trip
(`PASS count=2` on second run = persistence), `:memory:` DB works, WAL
round-trip + reopen + multi-handle + crash recovery, host
darwin/arm64 builds of libc/sqlite/memory unaffected, and word-learning-go
builds for wasip1 against these forks (via `-modfile` replaces, 36 MB wasm;
build-only — not run).

## Upstreaming

This scratch tree is a copy of the module-cache releases, not a git clone.
To submit: clone `cznic/libc`, `cznic/sqlite`, `cznic/memory` from GitLab,
transplant the `*_wasip1_wasm.go` files + glue + `etc.go` hook, and add
`wasip1/wasm` to `builder.json` (already done here). The graft approach is
the awkward part for a reviewer; the follow-up is teaching ccgo a wasm
target model so these files can be generated natively from wasi headers
instead of grafted from darwin.
