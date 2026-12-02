package offlinecabling

import (
	"bytes"
	"encoding/json"
	"io"
	"regexp"
	"strconv"
	"strings"
	"unicode/utf8"
)

const maxInput = 1 << 20

var recognizedKeys = strings.Fields("count next previous results id site device status value label name display object object_type object_id a_terminations b_terminations length length_unit color")

func canonicalKey(name string) bool {
	for _, key := range recognizedKeys {
		if strings.EqualFold(key, name) {
			return name == key
		}
	}
	return true
}

// readJSON accepts one bounded synthetic response, with exact case-sensitive keys.
func readJSON(data []byte) (map[string]any, bool) {
	if len(data) > maxInput || !utf8.Valid(data) || !validEscapes(data) {
		return nil, false
	}
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.UseNumber()
	root, valid := readValue(decoder, 0)
	if !valid {
		return nil, false
	}
	_, err := decoder.Token()
	obj, ok := root.(map[string]any)
	return obj, ok && err == io.EOF
}

func validEscapes(data []byte) bool {
	for pos := 0; pos < len(data); pos++ {
		if data[pos] != '\\' {
			continue
		}
		pos++
		if pos >= len(data) {
			return false
		}
		if data[pos] != 'u' {
			continue
		}
		if pos+5 > len(data) {
			return false
		}
		unit, err := strconv.ParseUint(string(data[pos+1:pos+5]), 16, 16)
		if err != nil || unit >= 0xdc00 && unit <= 0xdfff {
			return false
		}
		pos += 4
		if unit < 0xd800 || unit > 0xdbff {
			continue
		}
		if pos+7 > len(data) || data[pos+1] != '\\' || data[pos+2] != 'u' {
			return false
		}
		low, err := strconv.ParseUint(string(data[pos+3:pos+7]), 16, 16)
		if err != nil || low < 0xdc00 || low > 0xdfff {
			return false
		}
		pos += 6
	}
	return true
}

func readValue(decoder *json.Decoder, depth int) (any, bool) {
	if depth > 32 {
		return nil, false
	}
	token, err := decoder.Token()
	if err != nil {
		return nil, false
	}
	switch token {
	case json.Delim('{'):
		values := map[string]any{}
		for decoder.More() {
			key, err := decoder.Token()
			name, ok := key.(string)
			if err != nil || !ok || !canonicalKey(name) {
				return nil, false
			}
			if _, duplicate := values[name]; duplicate {
				return nil, false
			}
			value, ok := readValue(decoder, depth+1)
			if !ok {
				return nil, false
			}
			values[name] = value
		}
		end, err := decoder.Token()
		return values, err == nil && end == json.Delim('}')
	case json.Delim('['):
		var values []any
		for decoder.More() {
			value, ok := readValue(decoder, depth+1)
			if !ok {
				return nil, false
			}
			values = append(values, value)
		}
		end, err := decoder.Token()
		return values, err == nil && end == json.Delim(']')
	default:
		return token, true
	}
}

var decimal = regexp.MustCompile(`^(0|[1-9][0-9]*)(?:\.([0-9]+))?(?:[eE]([+-]?[0-9]+))?$`)

func exactDecimal(input any) (string, bool) {
	var text string
	switch value := input.(type) {
	case string:
		text = value
	case json.Number:
		text = value.String()
	default:
		return "", false
	}
	if len(text) > 64 {
		return "", false
	}
	parts := decimal.FindStringSubmatch(text)
	if parts == nil {
		return "", false
	}
	exponent := 0
	if parts[3] != "" {
		var err error
		exponent, err = strconv.Atoi(parts[3])
		if err != nil || exponent < -18 || exponent > 18 {
			return "", false
		}
	}
	digits := parts[1] + parts[2]
	point := len(parts[1]) + exponent
	if point < 0 {
		digits = strings.Repeat("0", -point) + digits
		point = 0
	}
	if point > len(digits) {
		digits += strings.Repeat("0", point-len(digits))
	}
	whole := strings.TrimLeft(digits[:point], "0")
	fraction := strings.TrimRight(digits[point:], "0")
	if len(whole) > 12 || len(fraction) > 6 || whole == "" && fraction == "" {
		return "", false
	}
	if whole == "" {
		whole = "0"
	}
	if fraction != "" {
		whole += "." + fraction
	}
	return whole, true
}
