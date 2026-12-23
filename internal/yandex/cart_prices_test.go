package yandex

import "testing"

func TestABasketSaysThatYandexUpdatedItsPrices(t *testing.T) {
	for _, updated := range []bool{false, true} {
		got, err := readCart("green_crate", &cartWire{PricesUpdated: updated})
		if err != nil || got.PricesUpdated != updated {
			t.Errorf("updated %v: read %v, %v", updated, got.PricesUpdated, err)
		}
	}
}
