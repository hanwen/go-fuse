# FUSE over io_uring

Since Linux 6.14, the kernel can pass FUSE requests to the server
through io_uring rather than `read(2)` and `write(2)` on `/dev/fuse`.
Set `MountOptions.IoUring` to use it. The kernel only offers it
(`CAP_OVER_IO_URING`) if the `fuse` module has `enable_uring=1`:

```
echo 1 > /sys/module/fuse/parameters/enable_uring
```

or boot with `fuse.enable_uring=1`.

## How it works

The kernel has a request queue for each possible CPU, and sends a
request to the queue of the CPU that the calling task runs on. The
server registers entries on each queue with `IORING_OP_URING_CMD`
(`FUSE_IO_URING_CMD_REGISTER`). An entry is a header buffer and a
payload buffer. When a request arrives, the kernel copies it into an
entry, and completes the command. The server writes the reply into
the same entry, and submits `FUSE_IO_URING_CMD_COMMIT_AND_FETCH`,
which sends the reply and makes the entry available again.

The kernel only switches to io_uring once every queue has an entry.
Until then, and for INIT, INTERRUPT, FORGET and notifications,
`/dev/fuse` is used, so the classic reader loop keeps running.

go-fuse sets up one io_uring for each queue, in `Server.Start`. A
thread that is locked to its OS thread and pinned to the CPU of the
queue owns the ring. The ring uses `IORING_SETUP_SINGLE_ISSUER` and
`IORING_SETUP_DEFER_TASKRUN`, so the kernel delivers requests when
the thread waits in `io_uring_enter`, rather than interrupting it.

By default, the queue thread runs the handler itself (inline). This
is fast, but a handler that blocks also blocks the other requests
from that CPU, and a handler that waits for another request from the
same CPU deadlocks. `SETLKW`, which waits for other requests by
design, always runs in its own goroutine. With `IoUringOptions.Async`,
every handler runs in its own goroutine, and passes the reply back to
the queue thread, which wakes up through an eventfd. That costs two
thread switches per request, which makes it slower than `/dev/fuse`
(see below).

## Buffers

Each entry needs a payload buffer of the kernel's maximum payload
size, `max(MaxWrite, MaxPages * pagesize)`, 128 KiB by default. The
buffers are anonymous memory, so they only take RAM where the kernel
or the server writes them: a metadata request only touches the first
page.

Since Linux 7.3 (`CAP_HAS_IO_URING_BUFPOOL`), the entries of a queue
can share a buffer pool (`FUSE_IO_URING_CMD_ADD_BUFPOOL`). The kernel
picks a free buffer for each request, and reports its offset. A
request without payload or reply data does not take a buffer. The
pool can also be registered with io_uring as a fixed buffer
(`IoUringOptions.RegisterBuffers`), so the kernel does not have to pin
and map the user pages for each request. A registered pool is pinned
in memory, all of it, and counts against `RLIMIT_MEMLOCK`.

## Zero-copy

On `/dev/fuse`, go-fuse answers a READ from a file descriptor
(`ReadResultFd`) by splicing the file into the device, which avoids
copying the data through user space. io_uring replies are not writes
to a file, so this does not work there.

Linux 7.3 has zero-copy for io_uring instead (`ZeroCopy`, needs
`CAP_SYS_ADMIN` and a buffer pool). For files opened with
`FOPEN_IO_URING_ZERO_COPY`, the kernel puts the pages of a READ or
WRITE into the io_uring buffer table of the entry, and the server
accesses them with fixed-buffer operations:

* A READ with a `ReadResultFd` is an `IORING_OP_READ_FIXED` from the
  backing file straight into the reader's pages. The reply is
  committed when the read completes.
* Other READ results, and WRITE data, go through a memfd (with
  `IORING_OP_READ_FIXED` and `IORING_OP_WRITE_FIXED`), as the handler
  needs them in memory. This costs a copy, as without zero-copy.

`LoopbackNode` sets `FOPEN_IO_URING_ZERO_COPY`. The kernel refuses it
together with `FOPEN_PASSTHROUGH`, so go-fuse drops it from
passthrough opens.

## Limitations

* `Server.Stop` parks the requests that arrive on the rings while
  stopped, and serves them after `Start`. `Shutdown` drops them.
* A connection that uses io_uring cannot be handed to another server
  with `NewServerFromDev`: the kernel holds the buffer addresses of
  the old server.
* The kernel decides the number of queues (`num_possible_cpus`); each
  needs a thread.

## Measurements

`benchmark/uring_test.go` compares the transports on a loopback file
system with passthrough off. Files are opened with `FOPEN_DIRECT_IO`,
so each `read(2)` or `write(2)` is one request, and the backing file
is in the page cache. Run it in a VM (see `kernel/README.md`):

```
GO_FUSE_VM_APPEND=fuse.enable_uring=1 kernel/run.bash <bench kernel> \
  benchmark -- -test.run='^$' -test.bench=Transport -test.count=3
```

Besides time, it reports CPU time of the process (client and server
together) and context switches per operation, and completions per
`io_uring_enter`.

Medians of 3 runs of 5000 operations, Linux 7.4-rc3 (bench config),
4 vCPU KVM guest on an i5-8350U. `depth` is the number of client
goroutines. Variants: `uring` is inline with per-entry buffers,
`async` a goroutine per request, `noaff` without CPU pinning, `pool`
a pool of 2 buffers per queue, `reg` a registered pool, `zc`
zero-copy (with a pool).

LOOKUP (stat with zero timeouts), µs/op and CPU µs/op:

| depth | dev | uring | async | noaff | pool |
|------:|----:|------:|------:|------:|-----:|
| 1  | 32.2 (30.7) | 13.9 (14.4) | 65.6 (71.5) | 29.1 (26.1) | 14.0 (14.4) |
| 4  | 19.8 (38.3) | 9.1 (18.8)  | 43.4 (56.2) | 16.6 (32.5) | 10.0 (22.4) |
| 64 | 15.0 (31.4) | 11.6 (22.4) | 28.3 (42.5) | 12.7 (22.6) | 11.4 (19.0) |

READ, MB/s:

| bs/depth | dev (splice) | uring | async | noaff | pool | reg | zc |
|---------:|----:|------:|------:|------:|-----:|----:|---:|
| 4k/1   | 309  | 727  | 151  | 329  | 620  | 689  | 589   |
| 4k/4   | 446  | 876  | 217  | 480  | 1030 | 1161 | 1349  |
| 128k/1 | 3924 | 3801 | 2200 | 2530 | 3446 | 3941 | 5138  |
| 128k/4 | 6647 | 7950 | 3330 | 5435 | 5379 | 7040 | 11126 |

WRITE, MB/s:

| bs/depth | dev | uring | async | noaff | pool | reg | zc |
|---------:|----:|------:|------:|------:|-----:|----:|---:|
| 4k/1   | 386  | 581  | 150  | 298  | 348  | 401  | 254  |
| 4k/4   | 217  | 438  | 106  | 241  | 302  | 296  | 180  |
| 128k/1 | 2992 | 3445 | 788  | 2402 | 2400 | 2359 | 2909 |
| 128k/4 | 2644 | 2979 | 1162 | 1303 | 2451 | 1879 | 2300 |

Extra RSS of a mount, after reading a 4 MiB file through it:
`/dev/fuse` 31 KiB, `uring` 308 KiB, `pool` 297 KiB, `zc` 152 KiB,
`reg` 4256 KiB (the registered pool is pinned: 4 queues × 8 buffers ×
128 KiB).

Conclusions:

* With inline handlers and CPU pinning, io_uring halves the latency
  and the CPU time of small requests. A request costs one
  `io_uring_enter` and two thread switches (the caller to the queue
  thread and back), where `/dev/fuse` needs `read(2)`, `write(2)` and
  waking a reader. All requests in these benchmarks take one
  completion per `io_uring_enter`, so the gain is not from batching.
* Pinning matters: without it, io_uring is about as fast as
  `/dev/fuse`.
* Handing requests to goroutines throws the gain away, and more.
* Zero-copy READ from a file is the fastest way to serve large reads,
  1.3x to 1.7x splice on `/dev/fuse`. Without zero-copy, large reads
  are about as fast as with splice.
* Zero-copy WRITE goes through a bounce buffer, which costs more than
  the normal copy, so only use zero-copy for files that are mostly
  read.
* Buffer pools and registered buffers make little difference in
  speed. Unregistered buffers only cost memory where they are used,
  so pools save little; a registered pool pins all of it.
* Writes with depth 4 contend on the inode lock of the backing file.

## Possible improvements

* An API for zero-copy writes, so a file system can write the
  request pages to a file with `IORING_OP_WRITE_FIXED`, rather than
  through a bounce buffer.
* Handle blocking handlers by adding queue threads with a single
  entry each when a handler takes long, like the `/dev/fuse` loop
  adds readers.
