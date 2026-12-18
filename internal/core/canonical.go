package core

import (
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"slices"
	"strconv"
	"unicode/utf16"
	"unicode/utf8"
)

const maxSafe = 1<<53 - 1

// encoding/json replaces unpaired surrogates. Reject them before decoding.
func validText(raw []byte) bool {
	if !utf8.Valid(raw) {
		return false
	}
	for i := 0; i < len(raw); i++ {
		if raw[i] != '\\' {
			continue
		}
		i++
		if i >= len(raw) || raw[i] != 'u' {
			continue
		}
		if i+4 >= len(raw) {
			return false
		}
		v, err := strconv.ParseUint(string(raw[i+1:i+5]), 16, 16)
		if err != nil {
			return false
		}
		i += 4
		if v < 0xd800 || v > 0xdfff {
			continue
		}
		if v >= 0xdc00 || i+6 >= len(raw) || string(raw[i+1:i+3]) != "\\u" {
			return false
		}
		w, err := strconv.ParseUint(string(raw[i+3:i+7]), 16, 16)
		if err != nil || w < 0xdc00 || w > 0xdfff {
			return false
		}
		i += 6
	}
	return true
}

func quoted(s string) string {
	var b bytes.Buffer
	b.WriteByte('"')
	for _, r := range s {
		switch r {
		case '"', '\\':
			b.WriteByte('\\')
			b.WriteRune(r)
		case '\b', '\t', '\n', '\f', '\r':
			b.WriteString(strconv.QuoteRune(r)[1:3])
		default:
			if r < 32 {
				fmt.Fprintf(&b, "\\u%04x", r)
			} else {
				b.WriteRune(r)
			}
		}
	}
	b.WriteByte('"')
	return b.String()
}

func canonicalValue(d *json.Decoder, depth int) (string, error) {
	if depth > 128 {
		return "", errors.New("JSON nesting limit")
	}
	token, err := d.Token()
	if err != nil {
		return "", err
	}
	switch v := token.(type) {
	case nil:
		return "null", nil
	case bool:
		return strconv.FormatBool(v), nil
	case string:
		return quoted(v), nil
	case json.Number:
		n, err := v.Int64()
		if err != nil || n > maxSafe || n < -maxSafe {
			return "", errors.New("expected safe integer")
		}
		return strconv.FormatInt(n, 10), nil
	case json.Delim:
		var b bytes.Buffer
		b.WriteRune(rune(v))
		fields := map[string]string{}
		for d.More() {
			var key string
			if v == '{' {
				k, err := d.Token()
				if err != nil {
					return "", err
				}
				var ok bool
				key, ok = k.(string)
				if !ok {
					return "", errors.New("invalid key")
				}
				if _, ok := fields[key]; ok {
					return "", errors.New("duplicate key")
				}
			}
			value, err := canonicalValue(d, depth+1)
			if err != nil {
				return "", err
			}
			if v == '{' {
				fields[key] = value
				continue
			}
			if b.Len() > 1 {
				b.WriteByte(',')
			}
			b.WriteString(value)
		}
		keys := make([]string, 0, len(fields))
		for k := range fields {
			keys = append(keys, k)
		}
		slices.SortFunc(keys, func(a, b string) int { return slices.Compare(utf16.Encode([]rune(a)), utf16.Encode([]rune(b))) })
		for i, k := range keys {
			if i > 0 {
				b.WriteByte(',')
			}
			b.WriteString(quoted(k))
			b.WriteByte(':')
			b.WriteString(fields[k])
		}
		end, err := d.Token()
		if err != nil {
			return "", err
		}
		b.WriteRune(rune(end.(json.Delim)))
		return b.String(), nil
	}
	return "", errors.New("unsupported JSON")
}

func Canonical(raw []byte) (string, error) {
	if !validText(raw) {
		return "", errors.New("invalid Unicode")
	}
	d := json.NewDecoder(bytes.NewReader(raw))
	d.UseNumber()
	value, err := canonicalValue(d, 0)
	if err != nil {
		return "", err
	}
	if _, err := d.Token(); err != io.EOF {
		return "", errors.New("trailing JSON")
	}
	return value, nil
}

func identity(kind string, payload any) (string, error) {
	raw, err := json.Marshal(map[string]any{"kind": kind, "schema": "eval/1", "payload": payload})
	if err != nil {
		return "", err
	}
	c, err := Canonical(raw)
	if err != nil {
		return "", err
	}
	return fmt.Sprintf("sha256:%x", sha256.Sum256([]byte(c))), nil
}
