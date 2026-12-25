# galben-storage-blockfile

Manages on-disk files containing serialized block and undo data.

This repository is an internal Go module of the Galben node (`galben.org/node/internal/storage/blockfile`).

## Features

- Appending and reading records by file reference
- File rotation, recovery and removal
- Disk space checks and partial record reads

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
