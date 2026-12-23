package yandex

import (
	"errors"
	"regexp"
	"strconv"
	"strings"
)

// exponents is the number of minor-unit digits of the currencies Yandex Eats trades in.
var exponents = map[string]int{"AMD": 2, "BYN": 2, "KGS": 2, "KZT": 2, "RUB": 2, "UZS": 2}

// CurrencyExponent gives the number of decimals of a currency's amounts, and false for a currency it does not know.
func CurrencyExponent(code string) (int, bool) {
	e, ok := exponents[code]
	return e, ok
}

var (
	decimal = regexp.MustCompile(`^([0-9]+)(?:\.([0-9]+))?$`)

	errBadAmount = errors.New("yandex: not a usable amount of money")
)

// ParseMoney reads an amount as Yandex writes it, a decimal text or a JSON number, into minor units.
// It refuses a sign, an exponent, a part smaller than the currency has and a currency it does not know.
func ParseMoney[T ~string](amount T, currency string) (Money, error) {
	exp, known := CurrencyExponent(currency)
	m := decimal.FindStringSubmatch(string(amount))
	if !known || m == nil {
		return Money{}, errBadAmount
	}
	frac := m[2] + strings.Repeat("0", exp)
	if strings.Trim(frac[exp:], "0") != "" {
		return Money{}, errBadAmount
	}
	minor, err := strconv.ParseInt(m[1]+frac[:exp], 10, 64)
	if err != nil {
		return Money{}, errBadAmount
	}
	return Money{Amount: minor, Currency: currency}, nil
}
