package confirm

import (
	"bufio"
	"errors"
	"io"

	"github.com/devXpro/family-hub/pkg/contract"
)

// The generator (docs/CONTRACT.md, "Minting a bundle"): how the phone makes a value of a mint's generate rule
// (contract.GenerateRule). Every candidate is uniformly random over its alphabet; the class check, MaxConsecutive and
// Pattern only reject candidates, never shape them, so a module or a hub can shorten a value down to the floor but
// never choose it. docs/snippets/generate-vector.json holds vectors that TestGenerateVector writes and checks, for the
// phone's tests. Go's Generate is the reference for receivers, fakes and test stands written in Go; it cannot evaluate
// a JavaScript pattern, so it takes the pattern check as a function (nil: none).

// ErrRules is the error of a rule no value fits: the floor, Min and Max leave no length, or no candidate of
// contract.GenerateMaxTries passed the checks. The phone answers it contract.ResultFailed with contract.ReasonRules.
var ErrRules = errors.New("confirm: no value fits the generate rule")

// The alphabets of the generator, in this order.
const (
	AlphabetLower  = "abcdefghijklmnopqrstuvwxyz"
	AlphabetUpper  = "ABCDEFGHIJKLMNOPQRSTUVWXYZ"
	AlphabetDigit  = "0123456789"
	AlphabetSymbol = "!#$%&*+-=?@^_" // contract.SymbolsExtended only
)

// generateBasicGroup is the length of a group of contract.SymbolsBasic: a dash follows every six characters.
const generateBasicGroup = 7

// GenerateLength is the length of the value the phone makes for r: the asked length within the phone's floor
// (contract.GenerateFloor, or Max when the site caps lower, never under contract.GenerateMinLength: max(8, min(12,
// Max))), the site's Min and its Max (contract.GenerateMaxLength when none). ErrRules when Min and the floor exceed
// Max.
func GenerateLength(r contract.GenerateRule) (int, error) {
	floor := contract.GenerateFloor
	if r.Max > 0 && r.Max < contract.GenerateFloor {
		floor = max(contract.GenerateMinLength, r.Max)
	}
	lo := max(floor, r.Min)
	hi := contract.GenerateMaxLength
	if r.Max > 0 {
		hi = r.Max
	}
	if lo > hi {
		return 0, ErrRules
	}
	return min(max(r.Length, lo), hi), nil
}

// generateAlphabet is the alphabet of symbols: lower, upper and digits for contract.SymbolsNone and
// contract.SymbolsBasic, and the symbols too for contract.SymbolsExtended.
func generateAlphabet(symbols string) (string, bool) {
	switch symbols {
	case contract.SymbolsNone, contract.SymbolsBasic:
		return AlphabetLower + AlphabetUpper + AlphabetDigit, true
	case contract.SymbolsExtended:
		return AlphabetLower + AlphabetUpper + AlphabetDigit + AlphabetSymbol, true
	}
	return "", false
}

// Generate makes a value of rule r from the random bytes of rng (crypto/rand.Reader, or a fixed stream in tests),
// read one byte at a time: GenerateLength characters, each drawn uniformly from the alphabet (a byte at or above the
// largest multiple of the alphabet's size is skipped, so there is no modulo bias), with contract.SymbolsBasic's dash
// at every seventh position but the last. A candidate is kept when it has a lower case letter, an upper case letter
// and a digit (and a symbol for contract.SymbolsExtended), no run of one character longer than r.MaxConsecutive (when
// set) and, when r.Pattern is set and match is not nil, match(candidate) holds; else the next candidate is drawn.
// After contract.GenerateMaxTries candidates, or for an unknown Symbols, it is ErrRules; an error of rng is returned
// as is. The value is a Go string, which nobody can overwrite (only the candidate buffers are cleared): Generate is for
// tests and Go clients (a fake phone, a test stand); the phone makes its values in its own code and wipes them.
func Generate(rng io.Reader, r contract.GenerateRule, match func(string) bool) (string, error) {
	n, err := GenerateLength(r)
	if err != nil {
		return "", err
	}
	alphabet, ok := generateAlphabet(r.Symbols)
	if !ok {
		return "", ErrRules
	}
	src, ok := rng.(io.ByteReader)
	if !ok {
		src = bufio.NewReader(rng)
	}
	c := make([]byte, n)
	for range contract.GenerateMaxTries {
		for i := range c {
			if r.Symbols == contract.SymbolsBasic && i%generateBasicGroup == generateBasicGroup-1 && i != n-1 {
				c[i] = '-'
				continue
			}
			k, err := pick(src, len(alphabet))
			if err != nil {
				clear(c)
				return "", err
			}
			c[i] = alphabet[k]
		}
		if acceptCandidate(c, r, match) {
			v := string(c)
			clear(c)
			return v, nil
		}
	}
	clear(c)
	return "", ErrRules
}

// pick draws a uniform number below k (k <= 256) from src: it skips every byte at or above 256 - 256 mod k.
func pick(src io.ByteReader, k int) (int, error) {
	limit := 256 - 256%k
	for {
		b, err := src.ReadByte()
		if err != nil {
			return 0, err
		}
		if int(b) < limit {
			return int(b) % k, nil
		}
	}
}

// acceptCandidate is Generate's check of one candidate.
func acceptCandidate(c []byte, r contract.GenerateRule, match func(string) bool) bool {
	var lower, upper, digit, symbol bool
	run, longest := 0, 0
	for i, ch := range c {
		switch {
		case ch >= 'a' && ch <= 'z':
			lower = true
		case ch >= 'A' && ch <= 'Z':
			upper = true
		case ch >= '0' && ch <= '9':
			digit = true
		case r.Symbols == contract.SymbolsExtended:
			symbol = true
		}
		if i > 0 && c[i-1] == ch {
			run++
		} else {
			run = 1
		}
		longest = max(longest, run)
	}
	switch {
	case !lower || !upper || !digit:
		return false
	case r.Symbols == contract.SymbolsExtended && !symbol:
		return false
	case r.MaxConsecutive > 0 && longest > r.MaxConsecutive:
		return false
	case r.Pattern != "" && match != nil && !match(string(c)):
		return false
	}
	return true
}
