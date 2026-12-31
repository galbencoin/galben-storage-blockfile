# galben-storage-blockfile

Manages on-disk files containing serialized block and undo data.

This repository is an internal Go module of the Galben node (`galben.org/node/internal/storage/blockfile`).

## Features

- Appending and reading records by file reference
- File rotation, recovery and removal
- Disk space checks and partial record reads

## Files and records

`OpenWithSpace` creates one directory below the store root and appends to numbered segments:

| Data | Directory | Segment names | Maximum segment size |
| --- | --- | --- | ---: |
| Blocks | `blocks` | `blk000000.dat` | 512 MiB |
| Undo data | `undo` | `rev000000.dat` | 512 MiB |

Each record has a 41-byte header with the `GLBN` marker, a format version, the data length and a SHA-256 checksum. A `Ref` identifies a record by file number, offset and data length. A record never spans two segments.

`Read` verifies the length and checksum. `Slice` reads part of a record without verifying its checksum, so the caller must check the data. The package does not lock. Its owner must serialize appends, rotation, recovery and removal.

## Recovery and durability

- `OpenWithSpace` does not inspect existing segments. Call `RecoverBoth` before the first append.
- Recovery validates every published end before it changes any file. `ErrCorrupt` means that no segment of either family was trimmed or removed.
- `PublishedEnd` returns the end to recover for the last published record of a segment. If the record header does not match the reference, it returns the file size, so that recovery keeps every byte.
- Recovery resets the append position and invalidates earlier checkpoints. If it fails with any other error, repeat it before appending.
- `Append` syncs the segment before it returns, and syncs the directory when it creates a segment.
- `Checkpoint` and `Rollback` remove records appended in the current process that have not been published. They do not replace recovery after a crash.
- Opening syncs the root directory, so the `blocks` and `undo` entries are durable before any record is published. The owner is responsible for the durability of the root directory itself.
- If `RemoveExisting` returns an error, repeat the call. The directory is synced again even if the file is already absent.
- Directory syncs are a no-op on Windows, where these directory guarantees do not apply.

## Errors

- `ErrCorrupt`: invalid references, damaged records and truncated records. Truncated records also match `io.EOF` or `io.ErrUnexpectedEOF`.
- `ErrSpace`: the append would use the configured free space reserve. A reserve of zero disables the check. The check supports Linux, macOS, FreeBSD and Windows. On other systems an append with a reserve returns an error.
- A missing segment matches `os.ErrNotExist` when reading, not `ErrCorrupt`.

## Flow

```text
startup: OpenWithSpace -> RecoverBoth(published ends) -> ready to append
write:   Checkpoint -> Append (write, sync) -> owner commits the Ref to its database
         on failure before the commit: Rollback(checkpoint)
read:    Ref -> Read (checksum) or Slice (no checksum)
prune:   Rotate -> move live records with Read and Append -> RemoveExisting
```

A record only exists for the rest of the node once its `Ref` is in the database. Bytes without a published `Ref` are discarded at the next startup.

## Ports and adapters

| Port | Direction | Adapters |
| --- | --- | --- |
| `func(string) (uint64, error)` in `OpenWithSpace` | Outbound | `Available`, with one implementation for each platform in `free_*.go` |
| File system | Outbound | The `os` package. Private variants receive the sync functions so that tests can simulate failures. |
| `*slog.Logger` in `OpenWithLogger` | Outbound, optional | `[storage-blockfile]` messages about the segments, without their path |

| Module | Relation |
| --- | --- |
| `galben-storage-disk` | Only owner. It opens both families, publishes references and requests recovery and pruning. |
| `galben-node` | Recognizes `ErrSpace` |
| `galben-config` | Provides the maximum segment sizes |
| `galben-storage` | Provides the directory sync of its `files` package |

## Example

Save this as `example_test.go` in this directory and run `go test -run Example`.

```go
package blockfile_test

import (
	"fmt"
	"os"

	"galben.org/node/internal/storage/blockfile"
)

func Example() {
	dir, err := os.MkdirTemp("", "blockfile")
	if err != nil {
		panic(err)
	}
	defer os.RemoveAll(dir)

	blocks, err := blockfile.OpenWithSpace(dir, false, 0, blockfile.Available)
	if err != nil {
		panic(err)
	}
	undo, err := blockfile.OpenWithSpace(dir, true, 0, blockfile.Available)
	if err != nil {
		panic(err)
	}
	if err = blockfile.RecoverBoth(blocks, undo, nil, nil); err != nil {
		panic(err)
	}
	ref, err := blocks.Append([]byte("block data"))
	if err != nil {
		panic(err)
	}
	data, err := blocks.Read(ref)
	fmt.Println(ref, string(data), err)
	// Output:
	// {0 0 10} block data <nil>
}
```

## Requirements

- Go 1.27.4 or later, as specified in `go.mod`.
- The Galben module versions pinned in `go.mod`, from the module cache or a configured proxy. To work on several modules together, add their sibling checkouts to a local Go workspace.
- The `golang.org/x/sys` version pinned in `go.mod`.

## Build

This is a library, so `go build` only checks that it compiles. The `free_*.go` files depend on the platform, so check the other targets too:

```sh
go build ./...
GOOS=windows go build ./...
GOOS=darwin go build ./...
```

## Testing

Run from this repository directory:

```sh
go test ./...
```

The `testnet` build tag does not change this module.

## License

Released into the public domain under the Unlicense. See [LICENSE](LICENSE) for details.
