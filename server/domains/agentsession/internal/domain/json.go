package domain

import (
	"bytes"
	"encoding/json/jsontext"
	"errors"
	"fmt"
	"io"
	"math/big"
	"strings"
)

type jsonNullValue struct{}

type jsonExactNumber string

// JSONValuesEqualLossless reports whether a and b each parse as a single valid
// JSON value (rejecting duplicate object keys and trailing tokens) and represent
// equal values without float64 precision loss.
// Numbers up to 128 bytes with exponent magnitude <= 999 compare via big.Rat;
// larger numbers fall back to exact raw token comparison.
func JSONValuesEqualLossless(a, b jsontext.Value) bool {
	na, errA := parseLosslessJSON(a)
	nb, errB := parseLosslessJSON(b)
	if errA != nil || errB != nil {
		return false
	}
	return losslessJSONNodesEqual(na, nb)
}

func parseLosslessJSON(raw jsontext.Value) (any, error) {
	dec := jsontext.NewDecoder(bytes.NewReader(raw))
	node, err := readLosslessJSONValue(dec)
	if err != nil {
		return nil, err
	}
	if _, eofErr := dec.ReadToken(); !errors.Is(eofErr, io.EOF) {
		return nil, errors.New("trailing tokens after JSON value")
	}
	return node, nil
}

func readLosslessJSONValue(dec *jsontext.Decoder) (any, error) {
	tok, err := dec.ReadToken()
	if err != nil {
		return nil, err
	}
	switch tok.Kind() {
	case 'n':
		return jsonNullValue{}, nil
	case 't', 'f':
		return tok.Bool(), nil
	case '"':
		return tok.String(), nil
	case '0':
		return parseLosslessJSONNumber(tok.String()), nil
	case '{':
		return readLosslessJSONObject(dec)
	case '[':
		return readLosslessJSONArray(dec)
	default:
		return nil, fmt.Errorf("unexpected JSON token kind %q", tok.Kind())
	}
}

func parseLosslessJSONNumber(raw string) any {
	if len(raw) <= 128 && !hasLargeExponent(raw) {
		if r, ok := new(big.Rat).SetString(raw); ok {
			return r
		}
	}
	return jsonExactNumber(raw)
}

func hasLargeExponent(raw string) bool {
	idx := strings.IndexAny(raw, "eE")
	if idx < 0 {
		return false
	}
	exp := raw[idx+1:]
	if len(exp) > 0 && (exp[0] == '+' || exp[0] == '-') {
		exp = exp[1:]
	}
	exp = strings.TrimLeft(exp, "0")
	return len(exp) > 3
}

func readLosslessJSONObject(dec *jsontext.Decoder) (map[string]any, error) {
	out := make(map[string]any)
	for dec.PeekKind() != '}' {
		keyTok, err := dec.ReadToken()
		if err != nil {
			return nil, err
		}
		key := keyTok.String()
		val, err := readLosslessJSONValue(dec)
		if err != nil {
			return nil, err
		}
		out[key] = val
	}
	if _, err := dec.ReadToken(); err != nil {
		return nil, err
	}
	return out, nil
}

func readLosslessJSONArray(dec *jsontext.Decoder) ([]any, error) {
	var out []any
	for dec.PeekKind() != ']' {
		val, err := readLosslessJSONValue(dec)
		if err != nil {
			return nil, err
		}
		out = append(out, val)
	}
	if _, err := dec.ReadToken(); err != nil {
		return nil, err
	}
	return out, nil
}

func losslessJSONNodesEqual(a, b any) bool {
	switch va := a.(type) {
	case jsonNullValue:
		_, ok := b.(jsonNullValue)
		return ok
	case bool:
		vb, ok := b.(bool)
		return ok && va == vb
	case string:
		vb, ok := b.(string)
		return ok && va == vb
	case jsonExactNumber:
		vb, ok := b.(jsonExactNumber)
		return ok && va == vb
	case *big.Rat:
		vb, ok := b.(*big.Rat)
		return ok && va.Cmp(vb) == 0
	case []any:
		return losslessJSONSlicesEqual(va, b)
	case map[string]any:
		return losslessJSONMapsEqual(va, b)
	default:
		return false
	}
}

func losslessJSONSlicesEqual(va []any, b any) bool {
	vb, ok := b.([]any)
	if !ok || len(va) != len(vb) {
		return false
	}
	for i := range va {
		if !losslessJSONNodesEqual(va[i], vb[i]) {
			return false
		}
	}
	return true
}

func losslessJSONMapsEqual(va map[string]any, b any) bool {
	vb, ok := b.(map[string]any)
	if !ok || len(va) != len(vb) {
		return false
	}
	for k, v := range va {
		ov, exists := vb[k]
		if !exists || !losslessJSONNodesEqual(v, ov) {
			return false
		}
	}
	return true
}
