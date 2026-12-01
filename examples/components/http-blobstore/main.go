// An HTTP file store over the host-served wasmcloud:blobstore. Uploads and
// downloads pass through the component as component-model stream<u8>
// values, so the component itself never holds a whole object in memory.
//
//	PUT    /files/{name}  store the request body as an object
//	GET    /files/{name}  stream an object back (honours a single Range)
//	DELETE /files/{name}  delete an object
//	GET    /files         list objects with their sizes
package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strconv"
	"strings"

	"go.bytecodealliance.org/wasi/wasihttp"
	"go.bytecodealliance.org/wasi/wasilog"
	"go.wasmcloud.dev/component/blobstore"
)

// containerName is the one container this component keeps its objects in.
const containerName = "files"

func init() {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /files", listHandler)
	mux.HandleFunc("PUT /files/{name}", putHandler)
	mux.HandleFunc("GET /files/{name}", getHandler)
	mux.HandleFunc("DELETE /files/{name}", deleteHandler)
	wasihttp.Handle(mux)
}

// object is the JSON shape of an object's metadata.
type object struct {
	Name string `json:"name"`
	Size uint64 `json:"size"`
}

// openContainer returns the container, creating it on first use. Two
// requests can race to create it; the loser sees ErrContainerAlreadyExists
// and simply opens the one the winner made.
func openContainer() (*blobstore.Container, error) {
	c, err := blobstore.GetContainer(containerName)
	if !errors.Is(err, blobstore.ErrNoSuchContainer) {
		return c, err
	}
	c, err = blobstore.CreateContainer(containerName)
	if errors.Is(err, blobstore.ErrContainerAlreadyExists) {
		return blobstore.GetContainer(containerName)
	}
	return c, err
}

// putHandler streams the request body into the blobstore. WriteData pumps
// r.Body into the host as it is read, so an upload of any size passes
// through in 16 KiB chunks.
func putHandler(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("name")
	log := wasilog.ContextLogger("put")

	c, err := openContainer()
	if err != nil {
		writeError(w, err)
		return
	}
	defer c.Drop()

	if err := c.WriteData(name, r.Body); err != nil {
		log.Warn("write failed", "object", name, "error", err)
		writeError(w, err)
		return
	}
	md, err := c.ObjectInfo(name)
	if err != nil {
		writeError(w, err)
		return
	}
	log.Info("stored", "object", name, "size", md.Size)
	writeJSON(w, http.StatusCreated, object{Name: md.Name, Size: md.Size})
}

// getHandler streams an object back. ObjectInfo runs first so a missing
// object is a 404 before any body is written, and so Content-Length and any
// Range can be resolved against the real size.
func getHandler(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("name")

	c, err := openContainer()
	if err != nil {
		writeError(w, err)
		return
	}
	defer c.Drop()

	md, err := c.ObjectInfo(name)
	if err != nil {
		writeError(w, err)
		return
	}

	w.Header().Set("Accept-Ranges", "bytes")
	w.Header().Set("Content-Type", "application/octet-stream")

	start, end, partial, err := parseRange(r.Header.Get("Range"), md.Size)
	if err != nil {
		w.Header().Set("Content-Range", fmt.Sprintf("bytes */%d", md.Size))
		http.Error(w, err.Error(), http.StatusRequestedRangeNotSatisfiable)
		return
	}
	if md.Size == 0 {
		w.Header().Set("Content-Length", "0")
		w.WriteHeader(http.StatusOK)
		return
	}

	// GetRange takes inclusive offsets on both ends, unlike a Go slice.
	body, err := c.GetRange(name, start, end)
	if err != nil {
		writeError(w, err)
		return
	}
	defer body.Close()

	w.Header().Set("Content-Length", strconv.FormatUint(end-start+1, 10))
	status := http.StatusOK
	if partial {
		w.Header().Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", start, end, md.Size))
		status = http.StatusPartialContent
	}
	w.WriteHeader(status)
	if _, err := io.Copy(w, body); err != nil {
		// The status line is already sent, so all that is left is to log.
		wasilog.ContextLogger("get").Warn("download cut short", "object", name, "error", err)
	}
}

// deleteHandler deletes an object. DeleteObject succeeds for a missing
// object too, so HasObject runs first to report a 404 rather than a silent
// success.
func deleteHandler(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("name")

	c, err := openContainer()
	if err != nil {
		writeError(w, err)
		return
	}
	defer c.Drop()

	ok, err := c.HasObject(name)
	if err != nil {
		writeError(w, err)
		return
	}
	if !ok {
		writeError(w, blobstore.ErrNoSuchObject)
		return
	}
	if err := c.DeleteObject(name); err != nil {
		writeError(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// listHandler lists every object with its size. ListObjects returns names in
// no particular order, so they are sorted for a stable response.
func listHandler(w http.ResponseWriter, r *http.Request) {
	c, err := openContainer()
	if err != nil {
		writeError(w, err)
		return
	}
	defer c.Drop()

	names, err := c.ListObjects()
	if err != nil {
		writeError(w, err)
		return
	}
	slices.Sort(names)

	objects := make([]object, 0, len(names))
	for _, name := range names {
		md, err := c.ObjectInfo(name)
		if errors.Is(err, blobstore.ErrNoSuchObject) {
			continue // deleted between the list and the lookup
		}
		if err != nil {
			writeError(w, err)
			return
		}
		objects = append(objects, object{Name: md.Name, Size: md.Size})
	}
	writeJSON(w, http.StatusOK, map[string][]object{"objects": objects})
}

// parseRange resolves a Range header against an object of the given size,
// returning inclusive start and end offsets. It understands one range of the
// forms "bytes=N-M", "bytes=N-", and "bytes=-N". No header, or one it does
// not understand (several ranges, another unit), selects the whole object,
// which RFC 9110 allows a server to do.
func parseRange(header string, size uint64) (start, end uint64, partial bool, err error) {
	whole := func() (uint64, uint64, bool, error) {
		if size == 0 {
			return 0, 0, false, nil
		}
		return 0, size - 1, false, nil
	}
	spec, ok := strings.CutPrefix(header, "bytes=")
	if !ok || strings.Contains(spec, ",") {
		return whole()
	}
	first, last, ok := strings.Cut(strings.TrimSpace(spec), "-")
	if !ok {
		return whole()
	}

	unsatisfiable := fmt.Errorf("range %q is outside the object's %d bytes", spec, size)
	if first == "" {
		// A suffix range: the final N bytes.
		n, perr := strconv.ParseUint(last, 10, 64)
		if perr != nil {
			return whole()
		}
		if n == 0 || size == 0 {
			return 0, 0, false, unsatisfiable
		}
		return size - min(n, size), size - 1, true, nil
	}

	start, perr := strconv.ParseUint(first, 10, 64)
	if perr != nil {
		return whole()
	}
	if start >= size {
		return 0, 0, false, unsatisfiable
	}
	end = size - 1
	if last != "" {
		e, perr := strconv.ParseUint(last, 10, 64)
		if perr != nil || e < start {
			return whole()
		}
		end = min(e, size-1)
	}
	return start, end, true, nil
}

// writeError maps a blobstore failure onto the HTTP status that means the
// same thing. Each case is a sentinel from the SDK, so none of this is string
// matching.
func writeError(w http.ResponseWriter, err error) {
	status := http.StatusInternalServerError
	switch {
	case errors.Is(err, blobstore.ErrNoSuchObject):
		status = http.StatusNotFound
	case errors.Is(err, blobstore.ErrAccessDenied):
		status = http.StatusForbidden
	case errors.Is(err, blobstore.ErrQuotaExceeded):
		status = http.StatusInsufficientStorage
	case errors.Is(err, blobstore.ErrStoreUnavailable):
		status = http.StatusServiceUnavailable
	case errors.Is(err, blobstore.ErrTimeout):
		status = http.StatusGatewayTimeout
	}
	http.Error(w, err.Error(), status)
}

// writeJSON encodes body as the JSON response. Headers must be set before
// WriteHeader, or they are silently dropped.
func writeJSON(w http.ResponseWriter, code int, body any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(body)
}

// Since this program does not run like a CLI, main is empty: the host calls
// the handler registered in init for each request.
func main() {}
