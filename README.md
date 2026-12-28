# galben-storage-blockfile

Manages on-disk files containing serialized block and undo data.

This repository is an internal Go module of the Galben node (`galben.org/node/internal/storage/blockfile`).

## Features

- Appending and reading records by file reference
- File rotation, recovery and removal
- Disk space checks and partial record reads

## Recovery and durability

- `Open` does not inspect existing segments. Call `Recover`, or `RecoverBoth` for a store with block and undo data, before the first append.
- Recovery validates every published end before it changes any file. `ErrCorrupt` means that no segment was trimmed or removed. `RecoverBoth` extends this guarantee to both families.
- Recovery resets the append position and invalidates earlier checkpoints. If it fails with any other error, repeat it before appending.
- Opening syncs the root directory, so the `blocks` and `undo` entries are durable before any record is published. The owner is responsible for the durability of the root directory itself.
- If `RemoveExisting` returns an error, repeat the call. The directory is synced again even if the file is already absent.
- Directory syncs are a no-op on Windows, where these directory guarantees do not apply.

## Errors

- `ErrCorrupt`: invalid references, damaged records and truncated records. Truncated records also match `io.EOF` or `io.ErrUnexpectedEOF`.
- `ErrSpace`: the append would use the configured free space reserve.
- A missing segment matches `os.ErrNotExist` when reading, not `ErrCorrupt`.

## Requirements

- Go 1.27.4 or later, as specified in `go.mod`.
- The related Galben modules in sibling directories, using the shared Go workspace.

## Testing

Run from this repository directory:

```sh
go test ./...
```

## License

Released into the public domain under the Unlicense. See [LICENSE](LICENSE) for details.
