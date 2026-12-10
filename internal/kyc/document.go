// Package kyc validates Brazilian identity documents (CPF for people, CNPJ for
// companies) by their check digits.
package kyc

import (
	"errors"
	"strings"
)

// DocumentType is the kind of document a valid number turned out to be.
type DocumentType string

// Document types.
const (
	CPF  DocumentType = "CPF"
	CNPJ DocumentType = "CNPJ"
)

// ErrInvalidDocument is returned for anything that is not a valid CPF or CNPJ.
var ErrInvalidDocument = errors.New("invalid CPF/CNPJ format")

// ValidateDocument accepts a CPF (11 digits) or CNPJ (14 digits), with or without
// punctuation, and reports which one it is.
func ValidateDocument(document string) (DocumentType, error) {
	digits := onlyDigits(document)
	switch len(digits) {
	case 11:
		if allSame(digits) || !cpfCheckDigitsMatch(digits) {
			return "", ErrInvalidDocument
		}
		return CPF, nil
	case 14:
		if allSame(digits) || !cnpjCheckDigitsMatch(digits) {
			return "", ErrInvalidDocument
		}
		return CNPJ, nil
	default:
		return "", ErrInvalidDocument
	}
}

func onlyDigits(s string) []int {
	out := make([]int, 0, len(s))
	for _, r := range s {
		if r >= '0' && r <= '9' {
			out = append(out, int(r-'0'))
		}
	}
	return out
}

func allSame(d []int) bool {
	for _, v := range d[1:] {
		if v != d[0] {
			return false
		}
	}
	return true
}

func cpfCheckDigitsMatch(d []int) bool {
	cpfDigit := func(n int) int {
		sum := 0
		for i := range n {
			sum += d[i] * (n + 1 - i)
		}
		r := (sum * 10) % 11
		if r == 10 {
			return 0
		}
		return r
	}
	return cpfDigit(9) == d[9] && cpfDigit(10) == d[10]
}

var (
	cnpjWeights1 = []int{5, 4, 3, 2, 9, 8, 7, 6, 5, 4, 3, 2}
	cnpjWeights2 = []int{6, 5, 4, 3, 2, 9, 8, 7, 6, 5, 4, 3, 2}
)

func cnpjCheckDigitsMatch(d []int) bool {
	cnpjDigit := func(weights []int) int {
		sum := 0
		for i, w := range weights {
			sum += d[i] * w
		}
		if r := sum % 11; r >= 2 {
			return 11 - r
		}
		return 0
	}
	return cnpjDigit(cnpjWeights1) == d[12] && cnpjDigit(cnpjWeights2) == d[13]
}

// Mask hides all but the last two digits, for logs.
func Mask(document string) string {
	digits := onlyDigits(document)
	if len(digits) < 2 {
		return "**"
	}
	return strings.Repeat("*", len(digits)-2) + string(rune('0'+digits[len(digits)-2])) + string(rune('0'+digits[len(digits)-1]))
}
