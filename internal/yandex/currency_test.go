package yandex

import (
	"encoding/json"
	"testing"
)

func TestMoneyIsReadExactlyOrNotAtAll(t *testing.T) {
	t.Parallel()
	for in, want := range map[string]int64{
		"524": 52400, "524.00": 52400, "1290.5": 129050, "0.07": 7, "524.1000": 52410, "0": 0,
		"92233720368547758.07": 9223372036854775807,
	} {
		if got, err := ParseMoney(in, "KZT"); err != nil || got != (Money{Amount: want, Currency: "KZT"}) {
			t.Errorf("%q: %v %v", in, got, err)
		}
	}
	for _, in := range []string{"", " 524", "524 ", "-1", "+1", "1e3", "1E3", "1.", ".5", "1,5", "1 290", "1.2.3", "524 ₸", "NaN",
		"0.001", "524.005", "92233720368547758.08", "99999999999999999999"} {
		if got, err := ParseMoney(in, "KZT"); err == nil {
			t.Errorf("%q was read as %v", in, got)
		}
	}
	if got, err := ParseMoney("1", "XXX"); err == nil {
		t.Errorf("an unknown currency was read: %v", got)
	}
}

func TestMoneyIsReadFromAJSONNumber(t *testing.T) {
	t.Parallel()
	var in struct{ Price json.Number }
	// A float would lose the last digit.
	if err := json.Unmarshal([]byte(`{"Price":90071992547409.93}`), &in); err != nil {
		t.Fatal(err)
	}
	if got, err := ParseMoney(in.Price, "RUB"); err != nil || got.Amount != 9007199254740993 {
		t.Fatalf("%v %v", got, err)
	}
}
