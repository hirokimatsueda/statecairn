// Package jsonapi encodes and decodes the subset of JSON:API that the
// Terraform CLI uses, with the standard library only.
//
// Attributes are plain Go structs with kebab-case json tags; there is no
// reflection-based mapping. Unknown request attributes are ignored so that
// newer CLI versions keep working.
package jsonapi

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"mime"
	"net/http"
	"strconv"
	"strings"
)

// MediaType is the JSON:API media type used for requests and responses.
const MediaType = "application/vnd.api+json"

// Resource is a resource object in a response.
type Resource struct {
	Type          string                  `json:"type"`
	ID            string                  `json:"id"`
	Attributes    any                     `json:"attributes,omitempty"`
	Relationships map[string]Relationship `json:"relationships,omitempty"`
	Links         map[string]string       `json:"links,omitempty"`
}

// ResourceID identifies a resource in a relationship.
type ResourceID struct {
	Type string `json:"type"`
	ID   string `json:"id"`
}

// Relationship is a relationship object. Data holds a ResourceID, a
// []ResourceID or nil (encoded as null).
type Relationship struct {
	Data  any               `json:"data"`
	Links map[string]string `json:"links,omitempty"`
}

// ToOne returns a to-one relationship, or a null one when id is empty.
func ToOne(typ, id string) Relationship {
	if id == "" {
		return Relationship{Data: nil}
	}
	return Relationship{Data: ResourceID{Type: typ, ID: id}}
}

// ToMany returns a to-many relationship. An empty list is encoded as [].
func ToMany(ids []ResourceID) Relationship {
	if ids == nil {
		ids = []ResourceID{}
	}
	return Relationship{Data: ids}
}

type document struct {
	Data     any        `json:"data"`
	Included []Resource `json:"included,omitempty"`
	Meta     any        `json:"meta,omitempty"`
}

// WriteResource writes a document whose primary data is one resource.
func WriteResource(w http.ResponseWriter, status int, r Resource, included []Resource) {
	write(w, status, document{Data: r, Included: included})
}

// WriteCollection writes one page of a collection with meta.pagination.
// total is the number of items in the whole collection.
func WriteCollection(w http.ResponseWriter, status int, items []Resource, p Page, total int, included []Resource) {
	if items == nil {
		items = []Resource{}
	}
	write(w, status, document{Data: items, Included: included, Meta: map[string]any{"pagination": p.meta(total)}})
}

// WriteList writes a whole collection without pages, for collections the
// server keeps small (workspace variables).
func WriteList(w http.ResponseWriter, status int, items []Resource) {
	if items == nil {
		items = []Resource{}
	}
	write(w, status, document{Data: items})
}

func write(w http.ResponseWriter, status int, v any) {
	var buf bytes.Buffer
	if err := json.NewEncoder(&buf).Encode(v); err != nil {
		// Attribute types are fixed structs, so this is a programming error.
		slog.Error("jsonapi: encode response", "err", err)
		status = http.StatusInternalServerError
		buf.Reset()
		_ = json.NewEncoder(&buf).Encode(errorDocument(internalError))
	}
	w.Header().Set("Content-Type", MediaType)
	w.Header().Set("Content-Length", strconv.Itoa(buf.Len()))
	w.WriteHeader(status)
	_, _ = w.Write(buf.Bytes())
}

// Error is an API error. Title and Detail are shown to CLI users, so they
// must not contain internal details such as SQL, stack traces or whether a
// resource the caller cannot see exists.
type Error struct {
	Status int
	Title  string
	Detail string
}

func (e *Error) Error() string {
	if e.Detail == "" {
		return e.Title
	}
	return e.Title + ": " + e.Detail
}

// Errors used by more than one handler.
var (
	// ErrNotFound is also returned when the caller lacks permission, so
	// that a resource's existence is not revealed.
	ErrNotFound   = &Error{Status: http.StatusNotFound, Title: "not found"}
	internalError = &Error{Status: http.StatusInternalServerError, Title: "internal error"}
)

type errorObject struct {
	Status string `json:"status"`
	Title  string `json:"title"`
	Detail string `json:"detail,omitempty"`
}

func errorDocument(e *Error) map[string][]errorObject {
	return map[string][]errorObject{"errors": {{Status: strconv.Itoa(e.Status), Title: e.Title, Detail: e.Detail}}}
}

// WriteError writes err as a JSON:API error document. Errors other than
// *Error become a 500 without details; the caller is expected to have
// logged them.
func WriteError(w http.ResponseWriter, err error) {
	var e *Error
	if !errors.As(err, &e) {
		e = internalError
	}
	write(w, e.Status, errorDocument(e))
}

// NotFound is an http.Handler that writes ErrNotFound.
func NotFound(w http.ResponseWriter, _ *http.Request) { WriteError(w, ErrNotFound) }

// Page is a requested page of a collection.
type Page struct {
	Number int // 1-based
	Size   int
}

// Page sizes.
const (
	DefaultPageSize = 20
	MaxPageSize     = 100
	// MaxPageNumber keeps Offset far from overflowing.
	MaxPageNumber = 1_000_000
)

// ParsePage reads page[number] and page[size]. Missing values take their
// defaults, a size above MaxPageSize is lowered to it, and values that are
// not positive integers, or page numbers above MaxPageNumber, are rejected.
func ParsePage(r *http.Request) (Page, error) {
	q := r.URL.Query()
	p := Page{Number: 1, Size: DefaultPageSize}
	for _, f := range []struct {
		key string
		dst *int
	}{{"page[number]", &p.Number}, {"page[size]", &p.Size}} {
		v := q.Get(f.key)
		if v == "" {
			continue
		}
		n, err := strconv.Atoi(v)
		if err != nil || n < 1 {
			return Page{}, &Error{Status: http.StatusBadRequest, Title: "invalid page parameter", Detail: f.key + " must be a positive integer"}
		}
		if f.key == "page[number]" && n > MaxPageNumber {
			return Page{}, &Error{Status: http.StatusBadRequest, Title: "invalid page parameter", Detail: "page[number] must be at most " + strconv.Itoa(MaxPageNumber)}
		}
		*f.dst = n
	}
	if p.Size > MaxPageSize {
		p.Size = MaxPageSize
	}
	return p, nil
}

// Offset is the number of items before the page, for SQL OFFSET.
func (p Page) Offset() int { return (p.Number - 1) * p.Size }

type pagination struct {
	CurrentPage int  `json:"current-page"`
	PrevPage    *int `json:"prev-page"`
	NextPage    *int `json:"next-page"`
	TotalCount  int  `json:"total-count"`
	TotalPages  int  `json:"total-pages"`
}

// meta computes meta.pagination. The CLI requests pages until
// current-page >= total-pages, so total-pages must be right or the CLI
// loops forever. An empty collection
// reports one page.
func (p Page) meta(total int) pagination {
	pages := (total + p.Size - 1) / p.Size
	if pages < 1 {
		pages = 1
	}
	m := pagination{CurrentPage: p.Number, TotalCount: total, TotalPages: pages}
	if p.Number > 1 {
		prev := min(p.Number-1, pages)
		m.PrevPage = &prev
	}
	if p.Number < pages {
		next := p.Number + 1
		m.NextPage = &next
	}
	return m
}

// ParseInclude returns the values of the include parameter and rejects any
// that are not in allowed. The error title contains "Invalid include
// parameter", which the CLI recognizes.
func ParseInclude(r *http.Request, allowed ...string) ([]string, error) {
	v := r.URL.Query().Get("include")
	if v == "" {
		return nil, nil
	}
	var out []string
	for _, name := range strings.Split(v, ",") {
		ok := false
		for _, a := range allowed {
			if name == a {
				ok = true
				break
			}
		}
		if !ok {
			return nil, &Error{Status: http.StatusBadRequest, Title: "Invalid include parameter"}
		}
		out = append(out, name)
	}
	return out, nil
}

// RequestResource is the primary data of a request document.
type RequestResource struct {
	ID            string
	Relationships map[string]json.RawMessage // the "data" member of each relationship
}

type requestDocument struct {
	Data *struct {
		Type          string                     `json:"type"`
		ID            string                     `json:"id"`
		Attributes    json.RawMessage            `json:"attributes"`
		Relationships map[string]json.RawMessage `json:"relationships"`
	} `json:"data"`
}

// DecodeResource reads a request document whose primary data is one
// resource of type wantType, and decodes its attributes into attrs (a
// pointer to a struct). The body is limited to maxBytes.
//
// It returns an *Error with status 415 for another media type, 413 for a
// body that is too large, 400 for malformed JSON, and 409 when data.type
// differs from wantType.
func DecodeResource(w http.ResponseWriter, r *http.Request, wantType string, maxBytes int64, attrs any) (*RequestResource, error) {
	var doc requestDocument
	if err := decodeBody(w, r, maxBytes, &doc); err != nil {
		return nil, err
	}
	if doc.Data == nil {
		return nil, &Error{Status: http.StatusBadRequest, Title: "malformed JSON:API document", Detail: "data must be a resource object"}
	}
	if doc.Data.Type != wantType {
		return nil, &Error{Status: http.StatusConflict, Title: "resource type mismatch", Detail: "data.type must be " + wantType}
	}
	if len(doc.Data.Attributes) > 0 && string(doc.Data.Attributes) != "null" {
		if err := json.Unmarshal(doc.Data.Attributes, attrs); err != nil {
			return nil, &Error{Status: http.StatusBadRequest, Title: "invalid attributes"}
		}
	}

	rels := map[string]json.RawMessage{}
	for name, raw := range doc.Data.Relationships {
		var rel struct {
			Data json.RawMessage `json:"data"`
		}
		if err := json.Unmarshal(raw, &rel); err != nil {
			return nil, &Error{Status: http.StatusBadRequest, Title: "invalid relationship", Detail: name}
		}
		rels[name] = rel.Data
	}
	return &RequestResource{ID: doc.Data.ID, Relationships: rels}, nil
}

// ToOneID returns the id of the to-one relationship name, which must refer
// to a resource of type wantType. ok is false when the relationship is
// absent or null.
func (rr *RequestResource) ToOneID(name, wantType string) (id string, ok bool, err error) {
	raw, present := rr.Relationships[name]
	if !present || len(raw) == 0 || string(raw) == "null" {
		return "", false, nil
	}
	var ref ResourceID
	if err := json.Unmarshal(raw, &ref); err != nil || ref.ID == "" {
		return "", false, &Error{Status: http.StatusBadRequest, Title: "invalid relationship", Detail: name}
	}
	if ref.Type != wantType {
		return "", false, &Error{Status: http.StatusConflict, Title: "resource type mismatch", Detail: name + " must refer to " + wantType}
	}
	return ref.ID, true, nil
}

// decodeBody checks the media type, reads at most maxBytes of the body and
// decodes it into v, rejecting anything after the document.
func decodeBody(w http.ResponseWriter, r *http.Request, maxBytes int64, v any) error {
	mt, params, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
	if err != nil || mt != MediaType || len(params) != 0 {
		return &Error{Status: http.StatusUnsupportedMediaType, Title: "unsupported media type", Detail: "Content-Type must be " + MediaType}
	}
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxBytes))
	if err != nil {
		var tooLarge *http.MaxBytesError
		if errors.As(err, &tooLarge) {
			return &Error{Status: http.StatusRequestEntityTooLarge, Title: "request body too large"}
		}
		return &Error{Status: http.StatusBadRequest, Title: "could not read request body"}
	}
	dec := json.NewDecoder(bytes.NewReader(body))
	if err := dec.Decode(v); err != nil {
		return &Error{Status: http.StatusBadRequest, Title: "malformed JSON:API document"}
	}
	if _, err := dec.Token(); err != io.EOF {
		return &Error{Status: http.StatusBadRequest, Title: "malformed JSON:API document"}
	}
	return nil
}

// DecodeResourceList reads a request document whose primary data is a
// list of resources of type wantType, and returns the attributes of each.
// Errors are as for DecodeResource.
func DecodeResourceList(w http.ResponseWriter, r *http.Request, wantType string, maxBytes int64) ([]json.RawMessage, error) {
	var doc struct {
		Data *[]struct {
			Type       string          `json:"type"`
			Attributes json.RawMessage `json:"attributes"`
		} `json:"data"`
	}
	if err := decodeBody(w, r, maxBytes, &doc); err != nil {
		return nil, err
	}
	if doc.Data == nil {
		return nil, &Error{Status: http.StatusBadRequest, Title: "malformed JSON:API document", Detail: "data must be a list of resource objects"}
	}
	out := make([]json.RawMessage, 0, len(*doc.Data))
	for _, d := range *doc.Data {
		if d.Type != wantType {
			return nil, &Error{Status: http.StatusConflict, Title: "resource type mismatch", Detail: "data[].type must be " + wantType}
		}
		out = append(out, d.Attributes)
	}
	return out, nil
}
