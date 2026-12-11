package identity

import (
	"encoding/json"
	"testing"

	"github.com/fduser123-coding/turgon/apis/v1alpha1"
)

// A numeric match field must normalize to the same value whatever type
// the connector decoded it as: connectors decode JSON with UseNumber
// (json.Number), SQL drivers give int64, and fmt.Sprint renders a
// float64 of 12345678 as "1.2345678e+07".
func TestExtractNumericExactField(t *testing.T) {
	fields := []v1alpha1.MatchField{{Field: "vat", Kind: v1alpha1.MatchExact}}
	want := "12345678"
	for _, v := range []any{"12345678", float64(12345678), json.Number("12345678"), int64(12345678), 12345678} {
		got := Extract(map[string]any{"vat": v}, fields)["exact:vat"]
		if got != want {
			t.Errorf("Extract(%T %v) = %q, want %q", v, v, got, want)
		}
	}
}
