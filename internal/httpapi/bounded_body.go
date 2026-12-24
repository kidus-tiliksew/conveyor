package httpapi

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
)

// taskRouteBodyLimit bounds the JSON body of a task, gate, and work-order route.
// taskCreateBodyLimit bounds JSON task intake, whose body field is the largest
// text those routes carry; it matches the MCP request bound, so one task body
// fits either intake (DEC-105(3); component-http-api invariant 17).
const (
	taskRouteBodyLimit  = 1 << 20
	taskCreateBodyLimit = 8 << 20
)

// accountRouteBodyLimit bounds the small JSON bodies of the sign-in, account,
// membership and access token routes. ownPasswordBodyLimit bounds the two
// passwords of a password change. workspaceDocumentBodyLimit bounds the
// configuration document of workspace creation and of the configuration PUT.
const (
	accountRouteBodyLimit      = 4096
	ownPasswordBodyLimit       = 2048
	workspaceDocumentBodyLimit = 2 << 20
)

// errBodyTooLarge reports a request body over its route's whole-body bound.
var errBodyTooLarge = errors.New("request body exceeds the size limit")

// decodeBoundedJSON decodes the whole request body through limit into v. A
// declared Content-Length over limit is refused before any read, and an
// unknown-length or chunked body is refused as soon as it passes limit, so
// bytes after a JSON value count toward the bound. Trailing whitespace is
// accepted and any other trailing data is refused. An oversized body returns
// errBodyTooLarge. The route answers the result with writeBodyDecodeError, or
// in its own failure shape (DEC-105(3); component-http-api invariants 15, 17).
func decodeBoundedJSON(w http.ResponseWriter, r *http.Request, limit int64, v any) error {
	body, err := readBoundedBody(w, r, limit)
	if err != nil {
		return err
	}
	if err := json.Unmarshal(body, v); err != nil {
		return fmt.Errorf("invalid JSON body: %w", err)
	}
	return nil
}

// decodeOptionalBoundedJSON is decodeBoundedJSON for a route whose body may be
// empty, which leaves v unchanged.
func decodeOptionalBoundedJSON(w http.ResponseWriter, r *http.Request, limit int64, v any) error {
	body, err := readBoundedBody(w, r, limit)
	if err != nil {
		return err
	}
	if len(bytes.TrimSpace(body)) == 0 {
		return nil
	}
	if err := json.Unmarshal(body, v); err != nil {
		return fmt.Errorf("invalid JSON body: %w", err)
	}
	return nil
}

// decodeStrictBoundedJSON is decodeBoundedJSON for a route that refuses unknown
// fields.
func decodeStrictBoundedJSON(w http.ResponseWriter, r *http.Request, limit int64, v any) error {
	body, err := readBoundedBody(w, r, limit)
	if err != nil {
		return err
	}
	decoder := json.NewDecoder(bytes.NewReader(body))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(v); err != nil {
		return fmt.Errorf("invalid JSON body: %w", err)
	}
	if err := decoder.Decode(new(any)); err != io.EOF {
		return errors.New("invalid JSON body: expected one JSON value")
	}
	return nil
}

// readBoundedBody reads the whole request body through limit. A declared
// Content-Length over limit is refused before any read, and an unknown-length
// or chunked body is refused as soon as it passes limit. An oversized body
// returns errBodyTooLarge.
func readBoundedBody(w http.ResponseWriter, r *http.Request, limit int64) ([]byte, error) {
	if r.ContentLength > limit {
		return nil, errBodyTooLarge
	}
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, limit))
	if err != nil {
		var tooLarge *http.MaxBytesError
		if errors.As(err, &tooLarge) {
			return nil, errBodyTooLarge
		}
		return nil, fmt.Errorf("read request body: %w", err)
	}
	return body, nil
}

// boundedJSONReader reads the whole request body through limit and returns the
// bytes for the route's own decoder, so the route keeps its rules for unknown
// fields, trailing data and empty bodies. The only error it returns is
// errBodyTooLarge, which the route answers with writeBodyTooLarge. Any other
// read failure reaches the decoder unchanged, so the route answers it as a
// decode failure.
func boundedJSONReader(w http.ResponseWriter, r *http.Request, limit int64) (io.Reader, error) {
	body, err := readBoundedBody(w, r, limit)
	if errors.Is(err, errBodyTooLarge) {
		return nil, err
	}
	if err != nil {
		return failedBodyReader{bodyReadCause(err)}, nil
	}
	return bytes.NewReader(body), nil
}

// failedBodyReader gives a decoder the error that broke the request body.
type failedBodyReader struct{ err error }

func (f failedBodyReader) Read([]byte) (int, error) { return 0, f.err }

// bodyReadCause returns the read error that readBoundedBody wrapped, for a
// route whose answer shows the text of the read error itself.
func bodyReadCause(err error) error {
	if cause := errors.Unwrap(err); cause != nil {
		return cause
	}
	return err
}

// parseWholeForm parses a multipart body and reads it to its end, both through
// one reader of limit bytes. The form parser stops at the closing boundary, so
// the rest is drained, or bytes after the form would pass the limit unnoticed.
// A declared Content-Length over limit is refused before any read. An
// oversized body returns errBodyTooLarge. The parser keeps up to memory bytes
// of file parts in memory and puts the rest in temporary files. Those files are
// removed on every failure. After a success the caller removes them.
func parseWholeForm(w http.ResponseWriter, r *http.Request, limit, memory int64) error {
	if r.ContentLength > limit {
		return errBodyTooLarge
	}
	r.Body = http.MaxBytesReader(w, r.Body, limit)
	err := r.ParseMultipartForm(memory)
	if err == nil {
		_, err = io.Copy(io.Discard, r.Body)
	}
	if err == nil {
		return nil
	}
	if r.MultipartForm != nil {
		_ = r.MultipartForm.RemoveAll()
	}
	return formReadError(err)
}

// parseWholeFormToLimit is parseWholeForm for a route that answers 413 for an
// oversized body even when the form is also malformed. The parser stops at the
// first syntax error, so the rest of the body is drained to find its size.
func parseWholeFormToLimit(w http.ResponseWriter, r *http.Request, limit, memory int64) error {
	err := parseWholeForm(w, r, limit, memory)
	if err == nil || errors.Is(err, errBodyTooLarge) {
		return err
	}
	if _, drainErr := io.Copy(io.Discard, r.Body); errors.Is(formReadError(drainErr), errBodyTooLarge) {
		return errBodyTooLarge
	}
	return err
}

// formReadError names an overflow of the form reader as errBodyTooLarge and
// leaves every other error as it is.
func formReadError(err error) error {
	var overflow *http.MaxBytesError
	if errors.As(err, &overflow) {
		return errBodyTooLarge
	}
	return err
}

// writeBodyTooLarge answers a body over its route's bound with 413.
func writeBodyTooLarge(w http.ResponseWriter) {
	http.Error(w, errBodyTooLarge.Error(), http.StatusRequestEntityTooLarge)
}

// writeBodyDecodeError answers a decodeBoundedJSON failure in the plain-text
// failure shape: 413 for an oversized body and 400 naming the problem for any
// other refusal.
func writeBodyDecodeError(w http.ResponseWriter, err error) {
	if errors.Is(err, errBodyTooLarge) {
		writeBodyTooLarge(w)
		return
	}
	http.Error(w, err.Error(), http.StatusBadRequest)
}
