package webdav

import (
	"errors"
	"io/fs"
	"net/http"
	"testing"

	"github.com/studio-b12/gowebdav"

	"github.com/bogware/bilge-pump/internal/storage"
)

func TestErrorClassification(t *testing.T) {
	nf := gowebdav.NewPathError("ReadStream", "/x", http.StatusNotFound)
	if !errors.Is(mapErr(nf), fs.ErrNotExist) {
		t.Error("404 should map to fs.ErrNotExist")
	}
	pf := gowebdav.NewPathError("MOVE", "/x", http.StatusPreconditionFailed)
	if !errors.Is(mapErr(pf), storage.ErrAlreadyExists) {
		t.Error("412 should map to ErrAlreadyExists")
	}
	locked := gowebdav.NewPathError("MkdirAll", "/x", http.StatusLocked)
	if !transient(locked) || !beforeBody(locked) {
		t.Error("423 during MkdirAll should be retryable before the body is sent")
	}
	if beforeBody(gowebdav.NewPathError("WriteStream", "/x", http.StatusLocked)) {
		t.Error("errors after the body was sent must not be retried")
	}
	if transient(gowebdav.NewPathError("GET", "/x", http.StatusForbidden)) {
		t.Error("403 is not transient")
	}
}
