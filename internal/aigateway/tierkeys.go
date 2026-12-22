package aigateway

import (
	"bytes"
	"encoding/json"
	"slices"
	"strconv"
)

// tierKeysByRow returns, per combo row of a GET /api/combos body, the keys
// of config.compositeTiers.tiers in the order OmniRoute 3.8.55 walks them
// (comboStructure.ts getCompositeTierStepOrder iterates Object.entries).
// rows is the row count collection found; a body whose rows do not line up
// gives nil keys, and orderByTiers then reports the order as unknown.
func tierKeysByRow(data []byte, rows int) [][]string {
	out := make([][]string, rows)
	var arr []json.RawMessage
	if json.Unmarshal(data, &arr) != nil {
		var obj map[string]json.RawMessage
		if json.Unmarshal(data, &obj) != nil {
			return out
		}
		// The same keys, in the same order, collection tries.
		for _, key := range []string{"combos", "items", "data"} {
			if json.Unmarshal(obj[key], &arr) == nil && arr != nil {
				break
			}
		}
	}
	if len(arr) != rows {
		return out
	}
	for i, row := range arr {
		var shape struct {
			Config struct {
				CompositeTiers struct {
					Tiers json.RawMessage `json:"tiers"`
				} `json:"compositeTiers"`
			} `json:"config"`
		}
		if json.Unmarshal(row, &shape) == nil {
			out[i] = objectKeys(shape.Config.CompositeTiers.Tiers)
		}
	}
	return out
}

// objectKeys lists an object's keys as JavaScript orders them: JSON.parse
// keeps a repeated key at its first position (its value is the last one, as
// Go's decoder also keeps), and Object.entries puts array-index keys first in
// ascending numeric order, then the other keys in insertion order. nil when
// raw is not an object.
func objectKeys(raw json.RawMessage) []string {
	dec := json.NewDecoder(bytes.NewReader(raw))
	if tok, err := dec.Token(); err != nil || tok != json.Delim('{') {
		return nil
	}
	keys := []string{}
	seen := map[string]bool{}
	for dec.More() {
		tok, err := dec.Token()
		if err != nil {
			return nil
		}
		key, _ := tok.(string)
		if !seen[key] {
			seen[key] = true
			keys = append(keys, key)
		}
		var skip json.RawMessage
		if dec.Decode(&skip) != nil {
			return nil
		}
	}
	var index, named []string
	for _, k := range keys {
		if arrayIndex(k) {
			index = append(index, k)
		} else {
			named = append(named, k)
		}
	}
	slices.SortFunc(index, func(a, b string) int {
		x, _ := strconv.ParseUint(a, 10, 32)
		y, _ := strconv.ParseUint(b, 10, 32)
		return int(int64(x) - int64(y))
	})
	return append(index, named...)
}

// arrayIndex reports a canonical array index: a decimal integer below
// 2^32-1 with no leading zero (ECMA-262 array index).
func arrayIndex(k string) bool {
	if k == "" || len(k) > 1 && k[0] == '0' {
		return false
	}
	n, err := strconv.ParseUint(k, 10, 64)
	return err == nil && n < 1<<32-1 && strconv.FormatUint(n, 10) == k
}
