package definition

import (
	"encoding/json/jsontext"
	"strconv"
	"strings"
)

// tooLarge says whether a number does not fit in 64 bits. Its value counts and not how
// it is written, so 1e400 and the same number with all its digits get one answer.
func tooLarge(n string) bool {
	_, err := strconv.ParseFloat(n, 64)
	return err != nil
}

// outOfRange says what is wrong with a number that is tooLarge.
func outOfRange(n string) string {
	if tooLarge(n) {
		return "is too large: a number must fit in 64 bits"
	}
	return ""
}

// longestNumber is how many characters a number of a run's input can have. Every 64-bit value
// can be written with fewer.
const longestNumber = 400

// hardToRead is outOfRange for the input of a run. The check against the schema turns a number
// into an exact fraction, which can take a second for one like 1e-1000000 or one with a million
// digits. Whoever writes a definition would only do this to themselves, but anyone can send an
// input.
func hardToRead(n string) string {
	if len(n) > longestNumber {
		return "is too long: a number can have " + strconv.Itoa(longestNumber) + " characters"
	}
	if why := outOfRange(n); why != "" {
		return why
	}
	mantissa, power := n, ""
	if i := strings.IndexAny(n, "eE"); i >= 0 {
		mantissa, power = n[:i], n[i+1:]
	}
	if f, _ := strconv.ParseFloat(n, 64); f != 0 {
		return ""
	}
	if strings.Trim(mantissa, "-0.") != "" {
		return "is too close to zero: a number must fit in 64 bits"
	}
	if e, err := strconv.Atoi(power); power != "" && (err != nil || max(e, -e) > longestNumber) {
		return "has an exponent that is too large" // Postgres refuses these
	}
	return ""
}

// canonicalNumber writes a number in the one form that is stored and hashed: a whole
// number with every digit, any other in the shortest form that gives the same 64-bit
// value. Postgres gives back all the digits of 1e21, so the engine writes them too.
// The number must not be tooLarge.
func canonicalNumber(n string) string {
	if digits, whole := wholeNumber(n); whole {
		return digits
	}
	f, _ := strconv.ParseFloat(n, 64)
	short := jsontext.Float(f).String()
	if digits, whole := wholeNumber(short); whole { // such as 9007199254740993.5
		return digits
	}
	return short
}

// wholeNumber returns every digit of a JSON number, or false when it has a fraction.
func wholeNumber(n string) (string, bool) {
	n, negative := strings.CutPrefix(n, "-")
	mantissa, power := n, ""
	if i := strings.IndexAny(n, "eE"); i >= 0 {
		mantissa, power = n[:i], n[i+1:]
	}
	before, after, _ := strings.Cut(mantissa, ".")
	digits := strings.TrimRight(before+after, "0")
	if strings.Trim(digits, "0") == "" {
		return "0", true
	}
	var exponent int64
	if power != "" {
		var err error
		if exponent, err = strconv.ParseInt(power, 10, 32); err != nil {
			return "", false // it fits in 64 bits, so it is next to nothing
		}
	}
	zeros := len(before) + int(exponent) - len(digits) // to write after the digits
	if zeros < 0 {
		return "", false
	}
	digits = strings.TrimLeft(digits, "0") + strings.Repeat("0", zeros)
	if negative {
		digits = "-" + digits
	}
	return digits, true
}
