package api

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"net/http"
	"strings"
	"unicode"

	"github.com/google/uuid"
)

const maxJSONDepth = 32

// decodeJSON strictly decodes a JSON object request body into dst:
//
//   - Content-Type must be application/json                 -> 415
//   - body larger than MAX_BODY_BYTES                         -> 413
//   - empty body (unless allowEmpty)                          -> 400 empty_body
//   - malformed JSON or trailing data after the object       -> 400 malformed_json
//   - duplicate keys (folded exactly like encoding/json)     -> 400 duplicate_key
//   - unknown fields                                          -> 400 unknown_field
//   - wrong JSON type for a field                             -> 400 invalid_field
//
// Duplicate keys matter for money: encoding/json silently keeps the LAST
// value, so {"amount":100,"amount":100000} could pass a proxy/WAF that reads
// the first value while we charge the second.
func decodeJSON(r *http.Request, dst any, allowEmpty bool) error {
	body, err := io.ReadAll(r.Body)
	if err != nil {
		var tooLarge *http.MaxBytesError
		if errors.As(err, &tooLarge) {
			return &requestError{status: http.StatusRequestEntityTooLarge, code: "body_too_large",
				message: fmt.Sprintf("request body must not exceed %d bytes", tooLarge.Limit)}
		}
		return badRequest("unreadable_body", "could not read request body")
	}
	if len(bytes.TrimSpace(body)) == 0 {
		if allowEmpty {
			return nil
		}
		return badRequest("empty_body", "request body must be a JSON object")
	}
	if ct := r.Header.Get("Content-Type"); !isJSONContentType(ct) {
		return &requestError{status: http.StatusUnsupportedMediaType, code: "unsupported_media_type",
			message: "Content-Type must be application/json"}
	}
	if err := checkDuplicateKeys(body); err != nil {
		return err
	}

	dec := json.NewDecoder(bytes.NewReader(body))
	dec.DisallowUnknownFields()
	if err := dec.Decode(dst); err != nil {
		return decodeError(err)
	}
	if _, err := dec.Token(); !errors.Is(err, io.EOF) {
		return badRequest("malformed_json", "request body must contain a single JSON object")
	}
	return nil
}

func isJSONContentType(ct string) bool {
	mt, _, err := mime.ParseMediaType(ct)
	return err == nil && mt == "application/json"
}

func decodeError(err error) error {
	var syntaxErr *json.SyntaxError
	var typeErr *json.UnmarshalTypeError
	switch {
	case errors.As(err, &syntaxErr), errors.Is(err, io.ErrUnexpectedEOF):
		return badRequest("malformed_json", "request body is not valid JSON")
	case errors.As(err, &typeErr):
		if typeErr.Field == "" {
			return badRequest("invalid_body", "request body must be a JSON object")
		}
		return badRequest("invalid_field", fmt.Sprintf("field %q must be a JSON %s", typeErr.Field, jsonKind(typeErr.Type.Kind().String())))
	case strings.HasPrefix(err.Error(), "json: unknown field "):
		return badRequest("unknown_field", strings.TrimPrefix(err.Error(), "json: ")+" is not allowed")
	}
	return badRequest("malformed_json", "request body is not valid JSON")
}

func jsonKind(goKind string) string {
	switch goKind {
	case "string":
		return "string"
	case "struct", "map":
		return "object"
	case "slice":
		return "array or string"
	}
	return "number"
}

// checkDuplicateKeys walks the JSON token stream and rejects any object with
// a repeated key, at any depth.
func checkDuplicateKeys(data []byte) error {
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.UseNumber()
	if err := walkJSON(dec, 0); err != nil {
		var reqErr *requestError
		if errors.As(err, &reqErr) {
			return reqErr
		}
		return badRequest("malformed_json", "request body is not valid JSON")
	}
	return nil
}

func walkJSON(dec *json.Decoder, depth int) error {
	if depth > maxJSONDepth {
		return badRequest("malformed_json", "request body is nested too deeply")
	}
	tok, err := dec.Token()
	if err != nil {
		return err
	}
	delim, ok := tok.(json.Delim)
	if !ok {
		return nil // scalar
	}
	switch delim {
	case '{':
		seen := make(map[string]struct{})
		for dec.More() {
			keyTok, err := dec.Token()
			if err != nil {
				return err
			}
			key, _ := keyTok.(string)
			folded := foldKey(key)
			if _, dup := seen[folded]; dup {
				return badRequest("duplicate_key", fmt.Sprintf("duplicate key %q in request body", key))
			}
			seen[folded] = struct{}{}
			if err := walkJSON(dec, depth+1); err != nil {
				return err
			}
		}
	case '[':
		for dec.More() {
			if err := walkJSON(dec, depth+1); err != nil {
				return err
			}
		}
	}
	_, err = dec.Token() // closing delimiter
	return err
}

// foldKey maps a JSON object key to the form encoding/json uses when it
// matches keys to struct fields: every rune is replaced by the smallest rune
// in its Unicode simple-fold orbit. That is wider than strings.ToLower: "ſ"
// (long s) matches "s", and "K" (Kelvin sign) matches "k". Folding the same
// way means two keys this check sees as different are never decoded into
// the same field (e.g. "password" and "paſsword").
func foldKey(key string) string {
	var b strings.Builder
	b.Grow(len(key))
	for _, r := range key {
		smallest := r
		for f := unicode.SimpleFold(r); f != r; f = unicode.SimpleFold(f) {
			smallest = min(smallest, f)
		}
		b.WriteRune(smallest)
	}
	return b.String()
}

// parseUUID accepts only the canonical 36-character form, so the same ID
// cannot be spelled several ways (braces, urn:uuid: prefix).
func parseUUID(field, s string) (uuid.UUID, error) {
	if len(s) != 36 {
		return uuid.Nil, badRequest("invalid_id", fmt.Sprintf("%s must be a UUID like 0b5c2c3e-8a1f-4c6e-9d2a-3f4b5c6d7e8f", field))
	}
	id, err := uuid.Parse(s)
	if err != nil {
		return uuid.Nil, badRequest("invalid_id", fmt.Sprintf("%s must be a UUID like 0b5c2c3e-8a1f-4c6e-9d2a-3f4b5c6d7e8f", field))
	}
	return id, nil
}
