package wolt

import (
	"encoding/json"
	"fmt"
	"sort"
)

// PurchaseDryRun builds the body for r, with the standard browser as Standard gives it, and sends nothing.
func (c *Client) PurchaseDryRun(r PurchaseRequest) ([]byte, error) {
	b, err := c.purchaseBody(r, Standard(c.now()).Browser)
	if err != nil {
		return nil, err
	}
	return json.Marshal(b)
}

// ShapeDiff lists where two JSON bodies differ in keys or kinds of value, ignoring the values. An
// empty list means got has the shape of want.
func ShapeDiff(got, want []byte) ([]string, error) {
	var g, w any
	if err := json.Unmarshal(got, &g); err != nil {
		return nil, err
	}
	if err := json.Unmarshal(want, &w); err != nil {
		return nil, err
	}
	var out []string
	diffShape("", g, w, &out)
	sort.Strings(out)
	return out, nil
}

func kind(v any) string {
	switch v.(type) {
	case nil:
		return "null"
	case map[string]any:
		return "object"
	case []any:
		return "array"
	case string:
		return "string"
	case float64:
		return "number"
	}
	return "bool"
}

func diffShape(path string, g, w any, out *[]string) {
	// A null stands for an optional value the other side has.
	if g == nil || w == nil {
		return
	}
	if kind(g) != kind(w) {
		*out = append(*out, fmt.Sprintf("%s: %s, want %s", path, kind(g), kind(w)))
		return
	}
	switch gv := g.(type) {
	case map[string]any:
		wv := w.(map[string]any)
		for k, v := range gv {
			if x, ok := wv[k]; ok {
				diffShape(path+"."+k, v, x, out)
			} else {
				*out = append(*out, path+"."+k+": not in want")
			}
		}
		for k := range wv {
			if _, ok := gv[k]; !ok {
				*out = append(*out, path+"."+k+": missing")
			}
		}
	case []any:
		wv := w.([]any)
		if len(gv) > 0 && len(wv) > 0 {
			diffShape(path+"[]", gv[0], wv[0], out)
		}
	}
}
