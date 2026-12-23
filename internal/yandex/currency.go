package yandex

// exponents is the number of minor-unit digits of the currencies Yandex Eats trades in.
var exponents = map[string]int{"AMD": 2, "BYN": 2, "KGS": 2, "KZT": 2, "RUB": 2, "UZS": 2}

// CurrencyExponent gives the number of decimals of a currency's amounts, and false for a currency it does not know.
func CurrencyExponent(code string) (int, bool) {
	e, ok := exponents[code]
	return e, ok
}
