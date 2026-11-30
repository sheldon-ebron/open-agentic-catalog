// Exact integer decoding for numeric declarations in discovery documents.
package jsondoc

import (
	"encoding/json"
	"strconv"
	"strings"
)

// Uint64 accepts JSON numbers whose mathematical value fits an unsigned
// 64-bit integer, regardless of decimal or exponent spelling.
func Uint64(raw []byte) (uint64, bool) {
	text := strings.TrimSpace(string(raw))
	var number json.Number
	if text == "" || text[0] == '"' || json.Unmarshal(raw, &number) != nil || number == "" {
		return 0, false
	}
	mantissa, exponentText, hasExponent := strings.Cut(strings.ToLower(string(number)), "e")
	unsigned, negative := strings.CutPrefix(mantissa, "-")
	whole, fraction, _ := strings.Cut(unsigned, ".")
	digits := strings.TrimLeft(whole+fraction, "0")
	if digits == "" {
		return 0, true
	}
	if negative {
		return 0, false
	}
	// Only powers small enough to offset this mantissa can yield 1..MaxUint64.
	// Bound the shift before arithmetic or padding, regardless of input exponent.
	exponent := 0
	if hasExponent {
		var err error
		exponent, err = strconv.Atoi(exponentText)
		if err != nil || exponent > len(text)+20 || exponent < -len(text) {
			return 0, false
		}
	}
	significant := strings.TrimRight(digits, "0")
	power := exponent - len(fraction) + (len(digits) - len(significant))
	if power < 0 || len(significant)+power > 20 {
		return 0, false
	}
	value, err := strconv.ParseUint(significant+strings.Repeat("0", power), 10, 64)
	return value, err == nil
}
