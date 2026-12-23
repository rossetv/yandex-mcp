package wolt

// exponents is the number of minor-unit digits of the currencies Wolt trades in.
var exponents = map[string]int{
	"EUR": 2, "DKK": 2, "SEK": 2, "NOK": 2, "CZK": 2, "PLN": 2, "HUF": 2, "RON": 2, "BGN": 2, "GBP": 2,
	"USD": 2, "CHF": 2, "ISK": 0, "JPY": 0, "KZT": 2, "GEL": 2, "RSD": 2, "ILS": 2, "AZN": 2, "UZS": 2,
	"HRK": 2, "CAD": 2, "AUD": 2,
}

// CurrencyExponent gives the number of decimals of a currency's amounts, and false for a currency it does not know.
func CurrencyExponent(code string) (int, bool) {
	e, ok := exponents[code]
	return e, ok
}
