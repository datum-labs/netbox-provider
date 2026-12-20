// SPDX-License-Identifier: AGPL-3.0-only

package fleet

import (
	"strings"
	"testing"
)

func TestNewIDHasFleetsForm(t *testing.T) {
	seen := map[string]bool{}
	first := map[byte]int{}
	for range 5000 {
		id := NewID()
		if len(id) != IDLength || !IsID(id) {
			t.Fatalf("NewID() = %q, want ten lowercase Crockford base32 characters starting with a letter", id)
		}
		if strings.ContainsAny(id, "ilou") {
			t.Fatalf("NewID() = %q contains a letter Crockford base32 excludes", id)
		}
		if id[0] >= '0' && id[0] <= '9' {
			t.Fatalf("NewID() = %q starts with a digit", id)
		}
		for i := range len(id) {
			if !strings.ContainsRune(IDAlphabet, rune(id[i])) {
				t.Fatalf("NewID() = %q has %q outside the alphabet", id, id[i])
			}
		}
		if seen[id] {
			t.Fatalf("NewID() repeated %q", id)
		}
		seen[id] = true
		first[id[0]]++
	}
	// 22 letters over 5000 draws: each is expected about 227 times. A letter
	// never drawn, or a digit drawn at all, means the first character is not
	// drawn from the letters.
	if len(first) != 22 {
		t.Fatalf("first characters drawn: %d distinct, want all 22 letters", len(first))
	}
}

func TestIsIDRejectsOtherForms(t *testing.T) {
	for _, name := range []string{"", "k7m2x9q4a", "k7m2x9q4abc", "7k7m2x9q4a", "K7M2X9Q4AB", "k7m2x9q4ai", "k7m2x9q4al", "k7m2x9q4ao", "k7m2x9q4au", "netbox-d6e24bd6be606a8873be3ef8"} {
		if IsID(name) {
			t.Errorf("IsID(%q) = true", name)
		}
	}
	if !IsID("k7m2x9q4ab") {
		t.Error(`IsID("k7m2x9q4ab") = false`)
	}
}
