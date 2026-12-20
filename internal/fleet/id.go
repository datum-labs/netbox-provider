// SPDX-License-Identifier: AGPL-3.0-only

package fleet

import (
	"crypto/rand"
	"regexp"
)

// Fleet names inventory records with a random, meaningless ID: ten
// characters of lowercase Crockford base32 (no i, l, o or u), the first a
// letter so that YAML never reads one as a number. A name carries nothing
// about the record it names.
const (
	// IDAlphabet is lowercase Crockford base32.
	IDAlphabet = "0123456789abcdefghjkmnpqrstvwxyz"
	// IDLength is the number of characters in an ID.
	IDLength = 10
)

var idPattern = regexp.MustCompile(`^[a-hjkmnp-tv-z][0-9a-hjkmnp-tv-z]{9}$`)

// IsID reports whether name has the form of a Fleet inventory ID.
func IsID(name string) bool { return idPattern.MatchString(name) }

// NewID returns a new random inventory ID from crypto/rand. Each character is
// drawn by rejection sampling, so none is more likely than another. It panics
// only if the system's random source fails, as crypto/rand does.
func NewID() string {
	letters := IDAlphabet[10:]
	out := make([]byte, IDLength)
	out[0] = pick(letters)
	for i := 1; i < IDLength; i++ {
		out[i] = pick(IDAlphabet)
	}
	return string(out)
}

// pick draws one character of alphabet uniformly. Bytes at or past the last
// whole multiple of the alphabet's length are rejected, because they would
// favour its first characters.
func pick(alphabet string) byte {
	limit := 256 - 256%len(alphabet)
	var b [1]byte
	for {
		if _, err := rand.Read(b[:]); err != nil {
			panic("reading crypto/rand: " + err.Error())
		}
		if int(b[0]) < limit {
			return alphabet[int(b[0])%len(alphabet)]
		}
	}
}
