package statestore

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"regexp"
	"strconv"
)

// MaxSerial bounds the serials statecairn stores:
// a serial must be below it.
const MaxSerial = int64(1) << 53

// ErrStateFormat is returned by SetSerial for a State it does not handle.
var ErrStateFormat = errors.New("statestore: unsupported State")

// jsonUint is a JSON number that is a non-negative integer, as Terraform
// writes a serial (tf:internal/states/statefile/version4.go:671, uint64).
var jsonUint = regexp.MustCompile(`^(0|[1-9][0-9]*)$`)

// SetSerial returns state with the value of its top-level "serial" replaced
// by serial, for a rollback. Only
// the digits of that value change: every other byte, including the order of
// the keys and the white space, is kept. The State must be a JSON object of
// format version 4 (tf:internal/states/statefile/version4.go:668-676) with
// exactly one "serial" that is a non-negative integer; anything else is
// ErrStateFormat. The rest of the State is checked to be JSON but is not
// read.
func SetSerial(state []byte, serial int64) ([]byte, error) {
	if serial < 0 || serial >= MaxSerial {
		return nil, errors.New("statestore: serial out of range")
	}
	dec := json.NewDecoder(bytes.NewReader(state))
	if tok, err := dec.Token(); err != nil || tok != json.Delim('{') {
		return nil, ErrStateFormat
	}
	var version, old json.RawMessage
	start := -1
	for dec.More() {
		tok, err := dec.Token()
		if err != nil {
			return nil, ErrStateFormat
		}
		key, ok := tok.(string)
		if !ok {
			return nil, ErrStateFormat
		}
		var raw json.RawMessage
		if err := dec.Decode(&raw); err != nil {
			return nil, ErrStateFormat
		}
		switch key {
		case "version":
			if version != nil {
				return nil, ErrStateFormat
			}
			version = raw
		case "serial":
			if old != nil {
				return nil, ErrStateFormat
			}
			old = raw
			// The decoder stops right after a value, and raw holds the
			// value without the white space before it.
			start = int(dec.InputOffset()) - len(raw)
		}
	}
	if tok, err := dec.Token(); err != nil || tok != json.Delim('}') {
		return nil, ErrStateFormat
	}
	if _, err := dec.Token(); err != io.EOF {
		return nil, ErrStateFormat
	}
	if string(version) != "4" || old == nil || !jsonUint.Match(old) {
		return nil, ErrStateFormat
	}
	if _, err := strconv.ParseUint(string(old), 10, 64); err != nil {
		return nil, ErrStateFormat
	}
	end := start + len(old)
	if start < 0 || end > len(state) || !bytes.Equal(state[start:end], old) {
		return nil, ErrStateFormat // the offset did not point at the value
	}
	out := make([]byte, 0, len(state)+20)
	out = append(out, state[:start]...)
	out = strconv.AppendInt(out, serial, 10)
	return append(out, state[end:]...), nil
}
