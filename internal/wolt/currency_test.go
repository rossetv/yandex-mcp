package wolt

import "testing"

func TestCurrencyExponentKnowsWoltCurrencies(t *testing.T) {
	for cur, want := range map[string]int{"EUR": 2, "ISK": 0, "JPY": 0} {
		if got, ok := CurrencyExponent(cur); !ok || got != want {
			t.Errorf("%s: %d %v", cur, got, ok)
		}
	}
	if _, ok := CurrencyExponent("XXX"); ok {
		t.Error("unknown currency known")
	}
}
