package httpapi

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"unicode"

	"github.com/tanapoom1997/club-registration/apps/api-go/internal/apperr"
)

// The request body is read the way Fastify 5 reads it for the Node api, since the web app and
// any other client already get its answers: which methods have a body, which content types are
// parsed, the 64 KiB limit, and the status of each failure. Routes that take uploads (G7) set
// their own limit.

// bodyLimit: JSON bodies in this API are tiny.
const bodyLimit = 64 << 10

const methodQuery = "QUERY"

// Fastify's token grammar for a media type (lib/content-type.js).
var mediaTypeToken = regexp.MustCompile("^[A-Za-z0-9_!#$%&'*+.^`|~-]+$")

type bodyKind int

const (
	bodyNone bodyKind = iota
	bodyJSON
	bodyText
)

// Body is a request's parsed body: nothing, a JSON value (checked to be one) or text.
type Body struct {
	kind bodyKind
	raw  []byte
}

// parseError is a body Fastify refuses before validation. Every one is answered as bad_request
// with the status Fastify gives it; those raised while reading the body also close the
// connection, since the client may still be sending.
type parseError struct {
	status int
	close  bool
}

func (e *parseError) Error() string { return "request body refused with " + strconv.Itoa(e.status) }

var (
	errMediaType   = &parseError{status: http.StatusUnsupportedMediaType}
	errTooLarge    = &parseError{status: http.StatusRequestEntityTooLarge, close: true}
	errInvalidBody = &parseError{status: http.StatusBadRequest, close: true}
	// QUERY (RFC 10008) without a Content-Type: Fastify refuses it before reading anything.
	errMissingContentType = &parseError{status: http.StatusBadRequest}
)

// readBody parses r's body as Fastify does. routeFound is false for a request that will be
// answered 404: Fastify still parses its JSON or text body (so a broken one is a 400 or 413),
// but a content type it has no parser for is no error then.
func readBody(r *http.Request, routeFound bool) (Body, error) {
	switch r.Method {
	case http.MethodPost, http.MethodPut, http.MethodPatch, http.MethodDelete, http.MethodOptions,
		methodQuery:
	default:
		// GET, HEAD, TRACE and methods Fastify does not know: any body is ignored.
		return Body{}, nil
	}

	values, hasType := r.Header["Content-Type"]
	if !hasType {
		if r.Method == methodQuery {
			return Body{}, errMissingContentType
		}
		if len(r.TransferEncoding) == 0 && r.ContentLength <= 0 {
			return Body{}, nil
		}
		// A body without a content type: no parser takes it.
		return unparsed(routeFound)
	}
	mediaType, ok := parseMediaType(values[0])
	if !ok {
		return Body{}, errMediaType
	}
	var kind bodyKind
	switch mediaType {
	case "application/json":
		kind = bodyJSON
	case "text/plain":
		kind = bodyText
	default:
		return unparsed(routeFound)
	}

	if r.ContentLength > bodyLimit {
		return Body{}, errTooLarge
	}
	raw, err := io.ReadAll(io.LimitReader(r.Body, bodyLimit+1))
	switch {
	case err != nil:
		// Fewer bytes than Content-Length announced, or a broken chunked encoding.
		return Body{}, errInvalidBody
	case len(raw) > bodyLimit:
		return Body{}, errTooLarge
	}
	if kind == bodyText {
		return Body{kind: bodyText, raw: raw}, nil
	}
	return parseJSON(raw)
}

func unparsed(routeFound bool) (Body, error) {
	if routeFound {
		return Body{}, errMediaType
	}
	return Body{}, nil
}

// parseMediaType is Fastify's ContentType: the lower-cased "type/subtype" before any ";", which
// must be two tokens. Parameters (charset included) are not checked.
func parseMediaType(header string) (string, bool) {
	mediaType, _, _ := strings.Cut(header, ";")
	typ, subtype, ok := strings.Cut(strings.ToLower(mediaType), "/")
	if !ok {
		return "", false
	}
	typ = strings.TrimLeftFunc(typ, isSpace)
	subtype = strings.TrimRightFunc(subtype, isSpace)
	if !mediaTypeToken.MatchString(typ) || !mediaTypeToken.MatchString(subtype) {
		return "", false
	}
	return typ + "/" + subtype, true
}

func isSpace(r rune) bool { return unicode.IsSpace(r) || r == '\uFEFF' }

const utf8BOM = "\xEF\xBB\xBF"

// parseJSON accepts exactly one JSON value with only whitespace around it, after a leading BOM
// (secure-json-parse drops one), and refuses prototype poisoning as Fastify does: any
// "__proto__" key, or a "constructor" object with a "prototype" key.
func parseJSON(raw []byte) (Body, error) {
	raw = bytes.TrimPrefix(raw, []byte(utf8BOM))
	if len(raw) == 0 || !json.Valid(raw) {
		return Body{}, errInvalidBody
	}
	if bytes.Contains(raw, []byte("proto")) || bytes.Contains(raw, []byte("constructor")) ||
		bytes.Contains(raw, []byte(`\u`)) {
		var v any
		if err := json.Unmarshal(raw, &v); err != nil || poisoned(v) {
			return Body{}, errInvalidBody
		}
	}
	return Body{kind: bodyJSON, raw: raw}, nil
}

func poisoned(v any) bool {
	switch v := v.(type) {
	case map[string]any:
		if _, ok := v["__proto__"]; ok {
			return true
		}
		if c, ok := v["constructor"].(map[string]any); ok {
			if _, ok := c["prototype"]; ok {
				return true
			}
		}
		for _, child := range v {
			if poisoned(child) {
				return true
			}
		}
	case []any:
		for _, child := range v {
			if poisoned(child) {
				return true
			}
		}
	}
	return false
}

// RequestBody is a request type: it names the JSON keys its schema knows, spelled as the
// contract spells them, because encoding/json would otherwise match "StudentID" to studentId.
type RequestBody interface {
	JSONFields() []string
}

// Validator is a request type that checks its decoded values (Zod's refinements).
type Validator interface {
	Validate() error
}

// Strictness says what a key the schema does not know does: Zod's strictObject refuses it
// (Strict), a plain object drops it (Strip).
type Strictness bool

// The two kinds of request schema.
const (
	Strict Strictness = true
	Strip  Strictness = false
)

var errValidation = apperr.New(apperr.ValidationError)

// decode turns a parsed body into dst the way the route's Zod schema would accept it: a JSON
// object whose keys match dst's exactly, then dst's own Validate. Anything else is a
// validation_error, as no body, text, an array or null fail an object schema in Node.
func decode(body Body, dst RequestBody, strictness Strictness) error {
	if body.kind != bodyJSON {
		return errValidation
	}
	var members map[string]json.RawMessage
	if err := json.Unmarshal(body.raw, &members); err != nil || members == nil {
		return errValidation
	}
	known := map[string]bool{}
	for _, field := range dst.JSONFields() {
		known[field] = true
	}
	kept := make(map[string]json.RawMessage, len(members))
	for key, value := range members {
		switch {
		case known[key]:
			kept[key] = value
		case strictness == Strict:
			return errValidation
		}
	}
	exact, err := json.Marshal(kept)
	if err != nil {
		return err
	}
	dec := json.NewDecoder(bytes.NewReader(exact))
	// Every key left is one JSONFields named; an unknown one here is a JSONFields without a struct
	// field behind it, a bug rather than the client's mistake.
	dec.DisallowUnknownFields()
	if err := dec.Decode(dst); err != nil {
		var typeErr *json.UnmarshalTypeError
		if errors.As(err, &typeErr) {
			return errValidation
		}
		return err
	}
	if v, ok := dst.(Validator); ok {
		if err := v.Validate(); err != nil {
			return errValidation
		}
	}
	return nil
}

// Optional is a field of a PATCH body that tells "not sent" (Set false) from "sent as null"
// (Null) from a value: maxActive: null turns a round's queue off, while leaving maxActive out
// keeps it.
type Optional[T any] struct {
	Set   bool
	Null  bool
	Value T
}

// UnmarshalJSON is called only for a key that is present.
func (o *Optional[T]) UnmarshalJSON(data []byte) error {
	o.Set = true
	if string(data) == "null" {
		o.Null = true
		return nil
	}
	return json.Unmarshal(data, &o.Value)
}
