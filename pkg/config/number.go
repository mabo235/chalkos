package config

import (
	"encoding/json"
	"math/big"
	"strconv"
	"strings"

	"github.com/chalkos-dev/chalkos/pkg/schema"
)

// maxExponent is the largest exponent of a number that Integral rewrites, so that 1e999999 does not
// become a million digits. A larger number stays as written; no integer field accepts it anyway.
const maxExponent = 1000

// Integral returns a copy of the decoded JSON value v in which whole numbers are in plain digits.
// For example, 100.0 and 1e2 become 100. JSON Schema's integer type accepts those spellings, but
// encoding/json refuses them for an integer field and CEL reads them as doubles.
//
// FromObject applies it to every document. The defaults in a schema keep the schema's spelling, so
// a value filled in from one, such as 1.0, must pass through Integral before it is compared with a
// config's value.
func Integral(v any) any {
	return schema.MapJSON(v, func(x any) any {
		if n, ok := x.(json.Number); ok {
			return integerSpelling(n)
		}
		return x
	})
}

// integerSpelling returns n in plain digits if n is a whole number, else n unchanged.
func integerSpelling(n json.Number) json.Number {
	s := string(n)
	if !strings.ContainsAny(s, ".eE") {
		return n
	}
	if i := strings.IndexAny(s, "eE"); i >= 0 {
		exp, err := strconv.Atoi(strings.TrimPrefix(s[i+1:], "+"))
		if err != nil || exp > maxExponent || exp < -maxExponent {
			return n
		}
	}
	r, ok := new(big.Rat).SetString(s)
	if !ok || !r.IsInt() {
		return n
	}
	return json.Number(r.Num().String())
}
