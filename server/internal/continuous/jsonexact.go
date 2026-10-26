package continuous

import (
	"bytes"
	"encoding/json"
	"math/big"
	"sort"
	"strings"
)

// CanonicalJSON writes a value decoded with json.Decoder.UseNumber in a canonical form for
// exact comparison: object keys sorted, strings JSON-escaped, and numbers by their exact
// decimal value (see CanonicalNumber), never through floating point. Two values have the
// same canonical form exactly when they are equal JSON values, with numbers compared
// mathematically (1 == 1.0 == 1e0, -0 == 0) and strings never equal to numbers.
func CanonicalJSON(v any) []byte {
	var b bytes.Buffer
	writeCanonical(&b, v)
	return b.Bytes()
}

func writeCanonical(b *bytes.Buffer, v any) {
	switch x := v.(type) {
	case nil:
		b.WriteString("null")
	case bool:
		if x {
			b.WriteString("true")
		} else {
			b.WriteString("false")
		}
	case string:
		s, _ := json.Marshal(x)
		b.Write(s)
	case json.Number:
		b.WriteString(CanonicalNumber(string(x)))
	case map[string]any:
		keys := make([]string, 0, len(x))
		for k := range x {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		b.WriteByte('{')
		for i, k := range keys {
			if i > 0 {
				b.WriteByte(',')
			}
			s, _ := json.Marshal(k)
			b.Write(s)
			b.WriteByte(':')
			writeCanonical(b, x[k])
		}
		b.WriteByte('}')
	case []any:
		b.WriteByte('[')
		for i, e := range x {
			if i > 0 {
				b.WriteByte(',')
			}
			writeCanonical(b, e)
		}
		b.WriteByte(']')
	default:
		// Not produced by a UseNumber decode; marshal as is.
		s, _ := json.Marshal(x)
		b.Write(s)
	}
}

// CanonicalNumber is the exact canonical text of a JSON number literal: an optional
// minus, the significant digits without leading or trailing zeros, and the decimal
// exponent. Zero (of either sign) is "0". Exponents 0..20 are written out as trailing
// zeros, others as "e<exp>", so a huge exponent stays a short string: its size is bounded
// by the literal's own length, nothing is expanded. The input must be a valid JSON number
// (as json.Number from a decoder is).
func CanonicalNumber(lit string) string {
	neg := strings.HasPrefix(lit, "-")
	lit = strings.TrimPrefix(lit, "-")
	mant, exp := lit, "0"
	if i := strings.IndexAny(lit, "eE"); i >= 0 {
		mant, exp = lit[:i], lit[i+1:]
	}
	ip, fp, _ := strings.Cut(mant, ".")
	digits := ip + fp
	e, ok := new(big.Int).SetString(exp, 10)
	if !ok {
		return "NaN:" + lit // not a JSON number; never equal to a real one
	}
	e.Sub(e, big.NewInt(int64(len(fp))))
	digits = strings.TrimLeft(digits, "0")
	if digits == "" {
		return "0"
	}
	trimmed := strings.TrimRight(digits, "0")
	e.Add(e, big.NewInt(int64(len(digits)-len(trimmed))))
	digits = trimmed
	var out strings.Builder
	if neg {
		out.WriteByte('-')
	}
	out.WriteString(digits)
	if e.IsInt64() && e.Int64() >= 0 && e.Int64() <= 20 {
		out.WriteString(strings.Repeat("0", int(e.Int64())))
	} else {
		out.WriteByte('e')
		out.WriteString(e.String())
	}
	return out.String()
}
