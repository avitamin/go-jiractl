package application

import (
	"bytes"
	"encoding/json"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/avitamin/go-jiractl/internal/domain"
)

// SelectJSON implements RFC 6901 and code-point ranges without rounding numbers.
func SelectJSON(data []byte, pointer string, offset, limit int, chars bool) (any, map[string]any, error) {
	v, err := ResolveJSONPointer(data, pointer)
	if err != nil {
		return nil, nil, err
	}
	return SelectJSONValue(v, pointer, offset, limit, chars)
}

// ResolveJSONPointer decodes an artifact once and resolves an RFC 6901 pointer.
// Array indexes use the RFC 6901 grammar: zero, or a positive decimal integer
// without a sign or leading zero. Object member names remain unrestricted.
func ResolveJSONPointer(data []byte, pointer string) (any, error) {
	var v any
	d := json.NewDecoder(bytes.NewReader(data))
	d.UseNumber()
	if d.Decode(&v) != nil {
		return nil, domain.Failure("STORAGE_ERROR", "invalid artifact JSON", 11)
	}
	if pointer != "" {
		if !strings.HasPrefix(pointer, "/") {
			return nil, domain.Failure("VALIDATION_FAILED", "invalid JSON pointer", 2)
		}
		for _, part := range strings.Split(pointer[1:], "/") {
			for n := 0; n < len(part); n++ {
				if part[n] == '~' {
					if n+1 >= len(part) || (part[n+1] != '0' && part[n+1] != '1') {
						return nil, domain.Failure("VALIDATION_FAILED", "invalid pointer escape", 2)
					}
					n++
				}
			}
			part = strings.ReplaceAll(strings.ReplaceAll(part, "~1", "/"), "~0", "~")
			switch obj := v.(type) {
			case map[string]any:
				var ok bool
				v, ok = obj[part]
				if !ok {
					return nil, domain.Failure("INVALID_REFERENCE", "pointer not found", 11)
				}
			case []any:
				if !validArrayIndex(part) {
					return nil, domain.Failure("INVALID_REFERENCE", "array pointer not found", 11)
				}
				n, err := strconv.Atoi(part)
				if err != nil || n >= len(obj) {
					return nil, domain.Failure("INVALID_REFERENCE", "array pointer not found", 11)
				}
				v = obj[n]
			default:
				return nil, domain.Failure("INVALID_REFERENCE", "pointer traverses scalar", 11)
			}
		}
	}
	return v, nil
}

func validArrayIndex(part string) bool {
	if part == "0" {
		return true
	}
	if part == "" || part[0] < '1' || part[0] > '9' {
		return false
	}
	for n := 1; n < len(part); n++ {
		if part[n] < '0' || part[n] > '9' {
			return false
		}
	}
	return true
}

// SelectJSONValue applies an array or character range to an already resolved value.
func SelectJSONValue(v any, pointer string, offset, limit int, chars bool) (any, map[string]any, error) {
	continuation := map[string]any{"pointer": pointer}
	if offset < 0 || limit < 1 {
		return nil, nil, domain.Failure("VALIDATION_FAILED", "invalid artifact range", 2)
	}
	if chars {
		text, ok := v.(string)
		if !ok || !utf8.ValidString(text) {
			return nil, nil, domain.Failure("VALIDATION_FAILED", "character range requires string", 2)
		}
		return SelectJSONRunes([]rune(text), pointer, offset, limit)
	} else if items, ok := v.([]any); ok {
		if offset > len(items) {
			return nil, nil, domain.Failure("VALIDATION_FAILED", "array offset beyond value", 2)
		}
		end := offset + min(limit, len(items)-offset)
		v = items[offset:end]
		continuation["total"] = len(items)
		if end < len(items) {
			continuation["next_offset"] = end
		}
	} else if offset != 0 {
		return nil, nil, domain.Failure("VALIDATION_FAILED", "offset requires array", 2)
	}
	return v, continuation, nil
}

// SelectJSONRunes ranges over a string that the caller already decoded once.
func SelectJSONRunes(runes []rune, pointer string, offset, limit int) (any, map[string]any, error) {
	if offset < 0 || limit < 1 {
		return nil, nil, domain.Failure("VALIDATION_FAILED", "invalid artifact range", 2)
	}
	if offset > len(runes) {
		return nil, nil, domain.Failure("VALIDATION_FAILED", "character offset beyond value", 2)
	}
	end := offset + min(limit, len(runes)-offset)
	continuation := map[string]any{"pointer": pointer}
	if end < len(runes) {
		continuation["next_char_offset"] = end
	}
	return string(runes[offset:end]), continuation, nil
}
