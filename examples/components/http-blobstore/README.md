# HTTP Blobstore

A small HTTP file store over the host-served `wasmcloud:blobstore@0.1.0`
interfaces, using the SDK's [`blobstore`](../../../component/blobstore)
package:

| Route | Does |
|---|---|
| `PUT /files/{name}` | stores the request body as an object, replacing any existing one |
| `GET /files/{name}` | streams the object back; honours a single `Range: bytes=...` |
| `DELETE /files/{name}` | deletes the object (404 if it does not exist) |
| `GET /files` | lists objects with their sizes |

Object bodies are native component-model `stream<u8>` values. On upload,
`Container.WriteData` pumps `r.Body` into the host as it is read; on download,
`Container.GetRange` hands back an `io.ReadCloser` that is copied straight to
the response. The component never holds a whole object in memory. The host
still buffers each object on its side today, so this keeps the component's
footprint flat rather than the host's.

## Prerequisites

- Go 1.27+
- [`wash`](https://wasmcloud.com/docs/installation) 2.x

On a fresh clone, download the Go modules first:

```shell
go mod download
```

componentize-go reads the SDK's WIT straight out of the module cache and does
not fetch it itself, so until the modules are downloaded `wash dev` and
`wash build` fail with `failed to read path for WIT [wit]`.

## Build

```shell
wash build
```

which runs the recipe in [.wash/config.yaml](./.wash/config.yaml):

```shell
go tool componentize-go -w 'wasmcloud:component-go/wasip3@0.2.0' \
  -w 'wasmcloud:examples/http-blobstore@0.1.0' \
  build -o build/http_blobstore.wasm
```

This is a **WASI P3** component: every `wasmcloud:blobstore` function is an
`async func`. It serves HTTP, so it names the SDK's `wasip3` world
(`wasi:http/handler@0.3.0`) alongside its own
[wit/world.wit](./wit/world.wit), which adds the three blobstore interfaces.
The default `wasip2` world would put it on P2 `wasi:http` and fail to link.
componentize-go downloads a patched Go toolchain for async worlds on first
use; see the [http-p3-streaming toolchain note](../http-p3-streaming#toolchain-note).

## Develop

```shell
wash dev
```

`wash dev` binds an in-memory blobstore to the component with no
configuration, so objects last until the session stops.

```shell
curl -X PUT --data-binary 'hello, blobstore' localhost:8000/files/hello.txt  # -> 201 {"name":"hello.txt","size":16}
curl localhost:8000/files/hello.txt                                         # -> hello, blobstore
curl -H 'Range: bytes=7-' localhost:8000/files/hello.txt                    # -> 206 blobstore
curl -H 'Range: bytes=100-' -i localhost:8000/files/hello.txt               # -> 416, Content-Range: bytes */16
curl localhost:8000/files                                                   # -> {"objects":[{"name":"hello.txt","size":16}]}
curl -X DELETE -i localhost:8000/files/hello.txt                            # -> 204
curl -i localhost:8000/files/hello.txt                                      # -> 404
```

Any file works as a body, and comes back byte for byte:

```shell
curl -X PUT --data-binary @photo.jpg localhost:8000/files/photo.jpg
curl -o copy.jpg localhost:8000/files/photo.jpg && cmp photo.jpg copy.jpg
```

To keep objects across restarts, give the import a filesystem backend in
`.wash/config.yaml`:

```yaml
dev:
  host_interfaces:
    - namespace: wasmcloud
      package: blobstore
      interfaces: [blobstore]
      version: "0.1.0"
      config:
        backend: filesystem
        root: tmp/blobstore
```

## Notes on the API

- **Containers.** Objects live in a container, and this component keeps
  everything in one named `files`. A container must exist before it can be
  opened, so `openContainer` creates it on first use, and treats
  `ErrContainerAlreadyExists` from a concurrent request as success.
- **Ranges are inclusive.** `GetRange(name, start, end)` returns bytes
  `start` through `end`, both included, so a whole object of `size` bytes is
  `GetRange(name, 0, size-1)`, and `GetData` is shorthand for that.
- **Delete is idempotent.** `DeleteObject` succeeds for an object that does
  not exist, so the handler checks `HasObject` first to answer 404.
- **Listing is unordered.** `ListObjects` returns names in no particular
  order; the handler sorts them.
- **Errors are sentinels.** `writeError` maps `ErrNoSuchObject`,
  `ErrAccessDenied`, `ErrQuotaExceeded`, `ErrStoreUnavailable`, and
  `ErrTimeout` onto HTTP statuses with `errors.Is`.

## Deploy to wasmCloud on Kubernetes

Push the component to an OCI registry, point `image` in
[deploy/deployment.yaml](./deploy/deployment.yaml) at it, and apply the
manifest:

```shell
wash oci push ghcr.io/<your-org>/http-blobstore:0.1.0 build/http_blobstore.wasm
kubectl apply -f deploy/deployment.yaml
```

The manifest declares the `wasmcloud:blobstore` host interface with no
`backend`, so the host uses its default, `in-memory`, and objects are lost
when the host restarts. For storage that outlives it, set `backend:
filesystem` there (the `root` is configured on the host group); which other
backends a host offers is up to its operator.

The routes are unauthenticated: anyone who can reach the component can read,
replace, and delete every object.
